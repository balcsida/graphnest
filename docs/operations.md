# Operations

Milestones 0-2 are local pilot development only. Start the pinned fixture stack with:

```sh
docker compose -f deploy/compose/compose.yml --profile fixture up -d --wait
docker compose -f deploy/compose/compose.yml --profile fixture ps
```

The isolated Compose fixture index uses repository ID `7` and the checked-in
registry at `deploy/compose/repositories.json`. Static mode does not connect to
PostgreSQL; durable server and indexer modes require it. Stop the stack with:

```sh
docker compose -f deploy/compose/compose.yml down
```

Run the server with the environment in the [local quick start](../README.md).
Use `GET /healthz` for process liveness. `GET /readyz` performs a bounded Zoekt
health query and returns 503 with `{"error":"unavailable"}` when Zoekt is not
ready. `GET /metrics` exposes Prometheus metrics. Search and readiness are

For an explicit low-volume degraded path, set `GRAPHNEST_SEARCH_BACKEND=github`
on the durable server. GitHub code search is authorization-scoped but eventual,
rate-limited, and reported as partial without an exact-SHA claim. Restore the
default `zoekt` value to roll back; no automatic fallback occurs.
bounded by the configuration caps documented in the README.

Keep Zoekt private. Compose keeps Zoekt and PostgreSQL on an internal network
and publishes Zoekt only to `127.0.0.1:6070` for the host processes. The pinned Zoekt
image runs as `linux/amd64`; this is deliberate for Apple-silicon hosts, where
Docker's emulation is needed because the pinned image has no arm64 variant.

## Durable local indexer

Durable Compose runs PostgreSQL, Zoekt, the server, and one indexer from
`compose.yml` and `durable.yml`:

```sh
docker compose \
  -f deploy/compose/compose.yml \
  -f deploy/compose/durable.yml \
  --profile durable up -d --wait
```

PostgreSQL is authoritative for repositories, authorization, jobs, indexed
SHAs, graph artifacts, and graph query data. Zoekt remains internal and is
published only on `127.0.0.1:6070` for local diagnostics. The indexer downloads
archives into a bounded ephemeral workspace separate from durable Zoekt
shards. No checkout volume, graph topology, or internal graph secret is
required.

For a source-tree run, start PostgreSQL and Zoekt, apply migrations, and run
the indexer with the documented GitHub App, database, data-directory, index
directory, Zoekt URL, worker, repository-size, free-space, and metrics
settings. `GRAPHNEST_DATA_DIR` must point to job-scoped ephemeral storage, while
`GRAPHNEST_INDEX_DIR` points to durable Zoekt shards. The indexer handles SIGINT and SIGTERM by cancelling active work and
releasing PostgreSQL leases. Keep checkout data job-scoped and logs free of
credentials.

Use `GET /healthz`, `GET /readyz`, and `GET /metrics` for service
diagnostics. A non-ready private backend returns a bounded `503` response.
Stop the local stack with:

```sh
docker compose -f deploy/compose/compose.yml down
```

## Backup, restore, and upgrade

PostgreSQL is the only state that needs a backup. It holds the repositories
and their indexed commits, access assignments, API tokens, sessions, OAuth
grants, audit events, uploaded SCIP indexes, graph generations, and the
dependency inventory. Back it up with the database platform's own tooling.
Keep the Secrets the deployment references in the same recovery plan: stored
GitHub user tokens cannot be read without the MCP OAuth sealing key.

The Zoekt index volume needs no backup. Its shards are rebuilt from GitHub.

### Lost or empty index volume

Nothing notices a missing shard. Search returns no matches and no error for
the affected repositories, `/readyz` stays ready, and the repositories still
show as `ready`. After losing the index volume, mark every repository as
pending in PostgreSQL:

```sql
update repositories set status = 'pending' where enabled and not archived;
```

The next reconcile, at most five minutes later, queues one job per repository
for its current default-branch commit, and the indexer works through them one
at a time; `GET /v1/admin/jobs` shows the queue. A repository whose default
branch moved since it was indexed comes back at the new commit, so SCIP indexes
and published graphs for the old commit stop applying, as after any push:
upload them again.

An administrator can queue a single repository with
`POST /v1/admin/repositories/{github_id}/reindex`. An administrator API token
reaches only the repositories it was issued for.

### Restoring PostgreSQL

1. Scale the server and the node to zero, so nothing writes while the database
   is replaced.
2. Restore the backup.
3. Start the release that wrote the backup, or a newer one. An older release
   must not run on a newer schema.
4. Wait for the reconcile that runs every five minutes. It queues every
   repository whose default branch moved after the backup; until such a
   repository is indexed again its matches are suppressed, because the shard
   and PostgreSQL disagree about the commit. If the index volume was lost as
   well, queue every repository as above.
5. Upload again the SCIP indexes and graph artifacts published after the
   backup. Tokens, sessions, and grants created after it are gone, and
   revocations made after it are undone, so review access before reopening
   the service.

### Upgrades

Migrations only move forward. `helm upgrade` applies them in a pre-upgrade
hook before it replaces any pod, so during a rolling upgrade the previous
release serves on the new schema for a short time.

- A release that the previous release cannot share a schema with says so in
  its changelog entry; 0.10.0 was one. For such a release stop the writers
  first, then run `helm upgrade`, which migrates and starts the new pods:

  ```sh
  kubectl -n graphnest scale deployment/graphnest-server statefulset/graphnest-node --replicas=0
  kubectl -n graphnest wait --for=delete pod -l app.kubernetes.io/instance=graphnest --timeout=5m
  ```

- Rolling back across a migration is not supported. `helm rollback` brings
  back the previous images, not the previous schema. Take a database backup
  before every upgrade; to go back, restore it with the previous release as
  described above.

## Graph operation and recovery

PostgreSQL stores graph artifacts, upload metadata, job state, nodes, and
edges. The server queries that state directly; there is no separate graph
owner, transport secret, synchronization loop, or derived graph volume.

### What builds a graph

A repository has up to three active graph generations: one v1 and, for v2, one
published and one SCIP-derived (see [graph storage](graph-storage.md)):

| Generation | Serves | Built by |
| --- | --- | --- |
| v1 | `context`, `impact`, `trace` (REST `/v1/graph/context`, `/impact`, `/trace`), unless a v2 generation answers them (see below) | The indexer's optional `graphnest-scanner enrich` run (`GRAPHNEST_SCANNER_PATH`, source `managed`); an administrator's v1 artifact upload to `POST /v1/graph/uploads` (`external`); or a SCIP upload whose v2 generation was dropped (`scip`, see [SCIP generation limits](#scip-generation-limits)). |
| v2 | `graph_capabilities`, `graph_discover`, `graph_callers`, `graph_callees`, `graph_files`, `graph_impact_radius`, `explore` (REST `/v1/graph/capabilities`, `/discover`, `/callers`, `/callees`, `/files`, `/impact-radius`, `/explore`) | Two slots: a SCIP upload to `POST /v1/scip/uploads` fills the SCIP-derived slot (producer `scip`), and a CodeGraph artifact published to `POST /v1/graph/uploads` with the v2 content type fills the published slot. The tools use the published generation when it is at the indexed commit, otherwise the SCIP-derived one. |

Nothing else builds a v2 generation. A default deployment therefore has no
graph for any repository until a SCIP index is uploaded for its indexed
commit, and the native scanner only produces v1: with scanner enrichment
alone, `context`, `impact` and `trace` work while the `graph_*` and `explore`
tools report `graph_missing`. Every generation is pinned to the exact indexed
commit, so each new default-branch commit needs a new SCIP upload (the CI job
described in the README) before the graph tools answer again; until then the
repository status reports `graph_status: stale`.

`context`, `impact` and `trace` keep their v1 request and response contract
but read whichever generation is at the indexed commit, in this order:

1. the published v2 generation;
2. a managed or external v1 graph;
3. the SCIP-derived v2 generation;
4. the SCIP-derived v1 graph.

A repository indexed with SCIP alone is therefore answered from its v2
generation and has no v1 graph. A SCIP upload derives the v1 graph only when
its v2 generation was dropped as too large or invalid, and step 4 answers for
that repository. An upload whose generation is stored retires the repository's
SCIP-derived v1 graph; it never touches a scanner or uploaded one. A scanner
or uploaded v1 graph stays ahead of the SCIP-derived generation because only it records `calls`
edges, which `trace` needs. Symbol UIDs do not change: a SCIP symbol is
`symbol:<SCIP symbol>` from either generation. For a published generation the
UID is `symbol:` followed by the entity's occurrence.

Answers from a SCIP-derived v2 generation differ from the v1 graph of the same
index in these ways:

- `kind` is the indexer's own kind in the v2 vocabulary (`class`, `struct`,
  `interface`, `module`, `method` and so on) where v1 derived `type`,
  `namespace` and `field` from the symbol string. The `kind` filter still
  accepts `type` (any type kind) and `namespace` (`namespace` or `module`).
- `name` is the indexer's display name when it records one, so a Go package
  is `greet`, not its import path.
- `language` and, when the indexer records it, `signature` are filled in.
- A symbol the index references but does not define has an empty `file_path`
  and a zero range (v1 used its first reference), so `include_content` returns
  no content for it.
- Local symbols (`symbol:local N`) are not entities and are not found.
- A reference to a package or namespace is an `imports` fact in v2 and is not
  listed under `references`.
- `resolution_reason` names the source of the edge (`scip_enclosing_range`,
  `scip_relationship`) instead of `scip`.
- Relations are still ordered by the related symbol's UID, in byte order.
  When two symbols have more reference sites between them than one page holds,
  the sites on each page are in file order, but which sites a page holds
  follows the v2 edge identity.

`commits` and the `graph_missing` boundary count follow the same choice: a
repository in scope counts as having a graph when either generation is at its
indexed commit.

The two v2 slots are independent. A SCIP upload never replaces, retires or
needs permission to coexist with a publisher's generation, and a publication
never touches the SCIP-derived one, so a publisher whose commit has gone stale
does not stop the graph tools answering from the current SCIP upload.

A SCIP-derived generation describes what the index records: entities at their
definitions with the indexer's kind, documentation and signature; `references`
edges from the innermost definition whose enclosing range contains each
reference occurrence (scip-go records enclosing ranges for functions and
methods; an indexer that records none attributes references to the file); one
`imports` edge per file and package; and `implements`, `type_of` and
`references` edges from SCIP relationships. SCIP records references, not call
expressions, so these generations contain no `calls` edges: `graph_callers`
and `graph_callees` list references. Columns are the indexer's own code units
(UTF-8 for scip-go), not UTF-16. SCIP carries no file contents, so there are
no file facts: `graph_files` lists nothing and `explore` returns graph facts
without source excerpts; read source with `read_file`.

### SCIP generation limits

A derived graph that does not fit a generation is dropped: the SCIP navigation
data is stored, the previous SCIP-derived generation is retired, the upload
derives the v1 graph instead, so `context`, `impact` and `trace` still answer,
and the repository status reports the published generation if there is one,
otherwise `graph_status: absent`. The limits are server settings:

| Variable | Default | Maximum | Meaning |
| --- | --- | --- | --- |
| `GRAPHNEST_SCIP_GENERATION_MAX_NODES` | `500000` | `2000000` | Entities: files plus non-local symbols. |
| `GRAPHNEST_SCIP_GENERATION_MAX_EDGES` | `2000000` | `10000000` | Edges: one per reference occurrence, plus containment, imports and relationships. |
| `GRAPHNEST_SCIP_GENERATION_MAX_BYTES` | `134217728` (128 MiB) | `4294967296` (4 GiB) | Artifact budget: the bytes of every string in the graph plus 16 per field. |

A value that is not a positive integer or is above its maximum stops the
server at startup. With the Helm chart, set them under `server.extraEnv`.

The byte budget is the limit a large repository reaches first. An edge names
its two symbols and its own identifier, so with symbols of about 110 bytes one
reference occurrence costs about 1.1 KiB: the default budget holds about
120,000 of them, far below the edge limit. Raise `MAX_BYTES` first, and the
counts only for a repository that reports them.

Why a generation was dropped is stored with the upload.
`GET /v1/graph/repositories/{id}/status` reports it as
`scip_generation_dropped`, for example `scip graph exceeds generation limits:
105000 entities and 600000 edges need more than the 134217728 byte artifact
budget`, until an upload for that repository is stored as a generation. The
server also logs it at `WARN` ("SCIP-derived graph generation dropped"). To
list every repository whose current upload has no generation:

```sql
select repositories.owner || '/' || repositories.name, scip_uploads.generation_dropped
from scip_uploads join repositories on repositories.id = scip_uploads.repository_id
where scip_uploads.generation_dropped is not null;
```

An existing upload is not converted when the limits change: upload the SCIP
index again for the indexed commit, or wait for the next push.

The server builds the graph in memory and writes it in the upload's
transaction, so a larger budget costs memory, time and disk in proportion.
Measured with a synthetic TypeScript-style index on a laptop against
PostgreSQL 18 (one upload at a time):

| Reference occurrences | Budget used | Upload time | Server memory at peak | Graph tables with indexes |
| --- | --- | --- | --- | --- |
| 70,000 | 75 MiB | 6 s | 0.3 GiB | 0.2 GB |
| 300,000 | 330 MiB | 38 s | 1.3 GiB | 0.85 GB |
| 600,000 | 660 MiB | 73 s | 2.6 GiB | 1.7 GB |

As a rule, give the server free memory of four times the budget for each
upload that can run at the same time, and expect about two minutes and 3 GB
of table and index space per million edges. A budget of 1 GiB therefore needs
about 4 GiB of headroom and holds roughly 900,000 reference occurrences; the
4 GiB maximum needs about 16 GiB. A server that runs out of memory is
restarted in the middle of the upload, which fails and leaves the previous
upload and generation in place. The v1 graph derived for a dropped generation
costs a similar amount per occurrence (57 s and 1.1 GiB for the 300,000 row),
so raising the budget for a repository that already uploads moves that cost
rather than adding to it. The replaced generation is deleted an hour later (see [Retired generations
and disk space](#retired-generations-and-disk-space)), so a repository
briefly holds two.

### Checking readiness

`GET /v1/repositories/{id}` (MCP `get_repository_status`) reports
`scip_status` and `graph_status` (`current`, `stale`, `absent` or `unknown`)
with `graph_commit` and `graph_producer`; the graph tools need
`graph_status: current`. `graph_*` describes the v2 generation the tools would
use: the first current one (published, then SCIP-derived); if none is current,
the published generation if present, else the SCIP-derived one; `absent` when
there is none. `GET /v1/graph/repositories/{id}/status` reports the v1 state
(`ready`, `fallback`, `pending`, `degraded` or `not_indexed`) and, under
`publication`, `active_generation`, which is the published slot only. A
publisher therefore sees its own generation go stale while the SCIP-derived
generation keeps the tools answering. That v1 state describes the v1 graph
alone: `context`, `impact` and `trace` also answer while it is `pending` when
a v2 generation is at the indexed commit. `scip_generation_dropped` is present
when the SCIP index uploaded for the indexed commit has no v2 generation and
says which [limit](#scip-generation-limits) its graph exceeded.

### Troubleshooting graph errors

REST answers `409` with one of these error codes; MCP tools return the same
message. Earlier releases reported all of them as `graph_not_ready` with the
message "graph is not ready".

| Code | Meaning | What to do |
| --- | --- | --- |
| `not_indexed` | The repository has no indexed commit yet. | Wait for indexing; check `status` and `error_code` in the repository status. |
| `graph_missing` | No generation is active for the indexed commit named in the message. Not retryable. | Upload a SCIP index for that commit, or publish a graph artifact; `graph_status` shows `absent` or `stale`. |
| `generation_changed` | The repository was re-indexed or its graph replaced while the request ran. Retryable. | Retry. |
| `discovery_unavailable` | The active v2 generation predates the current discovery projection. Not retryable. | Upload the SCIP index again or republish the artifact; a new generation carries the current projection. |
| `graph_not_ready` | Graph state is inconsistent for the request: facts outside the authorized scope, or generation metadata that does not match the selected commit. Not retryable. | Compare `graph_commit` with `indexed_sha` in the repository status and upload again if they differ. |

`context`, `impact` and `trace` report a repository without a graph
differently from the v2 tools, and answering them from v2 generations did not
change that:

- `404 not_found` means the `repo` selector matches no repository the token
  can read: the name is not the full `owner/name`, the repository is outside
  the token's scope, or it is disabled or archived. It never describes graph
  state.
- `409` is `ambiguous` (no `repo` given and more than one repository in
  scope, or a selector matching several), `branch_not_indexed`, `not_indexed`,
  `generation_changed` or `graph_not_ready`. `generation_changed` now also
  covers a v2 generation replaced while the request ran.
- A repository with no generation at its indexed commit answers `200` with
  `status: not_found` (`no_path` for `trace`) and a `graph_missing` boundary
  naming the repository; these calls never return `409 graph_missing`. The
  same request starts answering once either generation reaches the indexed
  commit, for example a SCIP upload for the new commit while a scanner graph
  is still at the previous one.

### Retired generations and disk space

Replacing a generation retires the previous one instead of deleting it, so a
request that pinned it just before the replacement still reads it and answers
`generation_changed`. The server deletes a retired generation an hour after it
was retired. Nothing reads one later than that: a cursor is checked against
the active generations, not the retired one, and a request lasts seconds. The
hour is there because a generation is stamped retired when the upload that
replaces it starts its transaction, and a large upload commits minutes later.

Every minute the server (durable mode; any replica, they do not block each
other) runs one pass:

1. It retires up to 500 SCIP-derived v1 graphs that nothing reads: those of
   repositories with a SCIP-derived v2 generation at the same commit or at the
   indexed commit. Releases before this one derived both from every upload.
   Scanner and uploaded v1 graphs are never retired this way.
2. It deletes the facts of generations retired for more than an hour, oldest
   first, in up to 20 transactions of at most 10,000 rows, and each generation
   row once its facts are gone: at most 200,000 rows a minute, about 12
   million an hour. A backlog larger than that waits for the next pass.

A pass that did something logs `retired SCIP-derived v1 graphs` or `pruned
retired graph generations` at `INFO` with the counts, and `GET /metrics`
exposes `graphnest_graph_retired_scip_v1_total`,
`graphnest_graph_pruned_generations_total` and
`graphnest_graph_pruned_rows_total`. A flat `pruned_rows` counter means there
is nothing left to delete. To see what is waiting:

```sql
select schema_version, count(*) as generations, sum(edge_count) as edges
from graph_uploads where not active group by schema_version;
```

Deleting rows frees space inside PostgreSQL, not on disk. Autovacuum makes the
space reusable, so `graph_edges`, `graph_nodes` and the `graph_v2_*` tables
stop growing and later generations fill the gaps, but the files keep their
size. Returning the space to the operating system is an operator decision and
GraphNest never does it:

- `VACUUM FULL graph_edges;` (and the other graph tables) rewrites the table
  and its indexes. It holds an `ACCESS EXCLUSIVE` lock for the whole rewrite,
  so every graph query and SCIP upload touching that table waits, and it needs
  free disk for the new copy. Run it in a maintenance window.
- `pg_repack` rewrites the table while it stays readable and writable and
  takes the exclusive lock only briefly at the start and the end. It needs the
  extension installed in the database and about the same free disk.

Wait until the pruned-rows counter is flat before either, or the rewrite
copies rows that are about to be deleted.

### Recovering existing repositories after an upgrade

Generations are built when an index is uploaded; the migration that
introduces per-slot generations (038, 039) adds none for existing uploads.
Repositories indexed with SCIP before the upgrade keep reporting
`graph_missing` from the v2 tools until their SCIP index is uploaded again.
Re-run the SCIP upload job for the current indexed commit (an upload for the
same commit replaces the previous one) or wait for the next default-branch
push, which uploads a new index anyway. No Helm value or environment variable
is involved.

Recovery of lost graph state uses the normal durable pipeline:

1. Restore PostgreSQL according to the database backup policy.
2. Requeue indexing for repositories whose current indexed SHA has no completed
   upload (`POST /v1/admin/repositories/{github_id}/reindex`;
   [Lost or empty index volume](#lost-or-empty-index-volume) covers all of them).
   For native enrichment, install `graphnest-scanner` in the indexer and
   set `GRAPHNEST_SCANNER_PATH` to that binary.
3. Confirm the indexer's `graphnest-scanner enrich` invocation or an exact-SHA
   SCIP upload stores a completed artifact for that repository ID and commit.
4. Retry the bounded graph operation.

Do not hand-edit graph nodes or edges. Rebuild them from the indexer's exact
source snapshot or an accepted exact-SHA SCIP upload. Running the scanner
without the indexer's `enrich` invocation only idles for compatibility; it does
not lease or complete graph work.

Graph request limits are configured with `GRAPHNEST_GRAPH_*` query settings.
Context, impact, and trace enforce traversal depth, fanout, node, edge, row,
request-byte, and response-byte caps. PostgreSQL queries are parameterized,
repository/upload/commit scoped, stable-ordered, and batch each relation
frontier.

### Publishing v2 graph generations

`POST /v1/graph/uploads` with `Content-Type:
application/vnd.graphnest.graph.v2+protobuf` publishes a v2 (CodeGraph)
generation for the repository's current indexed commit. Administrators need no
grant. Anyone else needs read access to the repository within their API token
ceiling *and* a publication grant, which an administrator adds or removes:

```sh
curl -X PUT "$GRAPHNEST/v1/graph/publication-grants" \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"repository_id":101,"subject":"42","allow":true}'
```

`subject` is the GraphNest user ID the API token belongs to. REST publication
accepts API tokens only; MCP OAuth access tokens are not valid here.

A publisher first reads `GET /v1/graph/repositories/{id}/status`. Its
`publication` block reports the accepted artifact versions, the upload limit,
whether this caller may publish, and the active generation. The upload then
names that generation:

```sh
curl -X POST "$GRAPHNEST/v1/graph/uploads?repository_id=101&commit=$SHA&expected_generation=7" \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/vnd.graphnest.graph.v2+protobuf' --data-binary @graph.pb
```

`expected_generation` names the active published generation; use `0` when none
is active. The v1 generation and the `scip` generation GraphNest derives from a
SCIP upload are separate slots, neither named nor retired by a v2 publication,
and SCIP uploads leave the published generation alone. Replacing a published
generation from another producer name needs `replace_producer=true`. The token,
grant and indexed commit are checked before the body is read and again after
parsing. The expected generation and
commit are compared under the repository lock.

| Response | Meaning | Publisher action |
| --- | --- | --- |
| `200`, `deduplicated: false` | New generation active; `replaced_generation` names the retired one | None |
| `200`, `deduplicated: true` | The active generation already holds this exact content (a retry) | None |
| `409 not_indexed` | `commit` is not the indexed commit | Re-index at the new commit |
| `409 generation_conflict` | Another publication or a new indexed commit landed since preflight | Read status again and decide |
| `409 producer_conflict` | Active published generation is from another producer | Retry with `replace_producer=true` if intended |
| `403 forbidden` | No grant, or no publisher identity | Ask an administrator for a grant |

Each generation records its publisher (`api_token:<user id>`), producer,
commit, verified content hash, and activation/retirement times in
`graph_uploads`, which is the publication audit trail. Revoking a grant does
not retire generations already published.

### Importing a local CodeGraph index

`graphnest graph import codegraph` (`cmd/graphnest`) converts a colleague's
existing CodeGraph index into the v2 artifact. It is the only GraphNest binary
that links a SQLite reader, the pure-Go `modernc.org/sqlite` (BSD-3-Clause,
SQLite 3.53.4); a test fails the build if any server command depends on it,
so the `CGO_ENABLED=0` server images are unchanged. The index is opened
through a `file:` URI with `mode=ro` inside one read-only transaction: a live
CodeGraph writer in WAL mode keeps working, committed WAL content is read,
uncommitted content is not, and the database, `-wal` and `-shm` files are
not modified. Schema versions 9, 10 and 11 (CodeGraph 1.6.0, 1.6.1 and
1.6.2) are accepted; the version comes from `schema_versions` and the
required columns, and other versions fail with the version found and what to
do. Schema 10 and 11 add `synthesis_inputs`, which becomes a
`codegraph.synthesis-input` extension on each file; indexes, FTS tables and
`name_segment_vocab` are derived data, not facts.

```sh
graphnest graph import codegraph --dry-run --repo /path/to/checkout --repository-id 101
graphnest graph import codegraph --output graph.pb --repo /path/to/checkout --repository-id 101
```

Neither form contacts the server. Both print the index and producer version,
the commit, counts by kind, unresolved references and files with extraction
errors, the artifact size and content hash, and a `freshness` block.
Freshness compares the index with the content of the commit, never with the
working tree: `git archive` of the commit is streamed once and every indexed
file is hashed with the rules captured from the pinned CodeGraph builds
(`test/fixtures/codegraph*/producer-rules.json`, embedded in the tool):
SHA-256 of Node's UTF-8 decoding of the bytes, or from CodeGraph 1.6.1 the
stamp `codegraph:oversize:<size>` above 1 MiB. The block lists `modified`
files, indexed files `not_in_commit` (untracked or deleted content), and
source files at the commit that CodeGraph would have indexed but the index
lacks (`not_indexed`), using CodeGraph's extension map and default ignore
patterns, the root `.gitignore` and the `exclude`, `include` and `extensions`
of `codegraph.json`, all taken from the commit and evaluated with `git
check-ignore` in a scratch repository. `status` is `fresh` only when all
three lists are empty; `unverifiable` when the producer version has no
captured rules, when an indexed path is a symlink or submodule at the commit,
or when `--repo` is not a repository that has the commit. Nested `.gitignore`
files, `includeIgnored`, embedded repositories, `.git/info/exclude` and
`export-ignore` attributes are not modelled: files they affect appear as
coverage gaps or as not in the commit, which fails closed.

`--output FILE` writes the artifact, with its content hash set, only when the
index is `fresh`, CodeGraph's `index_state` is `complete` and the file is not
inside the CodeGraph data directory; otherwise the report is still printed,
the reason goes to stderr and the exit code is 1.

```sh
graphnest graph import codegraph --repo /path/to/checkout --repository-id 101   # import and publish
graphnest graph upload graph.pb --repository-id 101 [--expected-generation 7] [--replace-producer]
```

Publication follows the contract above from the command line. The preflight
reads `GET /v1/repositories/{id}` and `GET /v1/graph/repositories/{id}/status`
and refuses, before anything is uploaded, when the indexed commit differs
from the artifact's commit (run CodeGraph on a checkout of the indexed commit
and import again; there is no force flag), when `publication.permitted` is
false (an administrator grants the token's user with `PUT
/v1/graph/publication-grants`), when `--expected-generation` does not name
the active published generation, or when that generation belongs to another
producer and `--replace-producer` is absent. The upload names the observed
generation as `expected_generation`. Transport errors and `5xx` answers are
retried up to three times with a short pause; identical content is
deduplicated by the server, so a retry after a lost response reports
`deduplicated: true` instead of publishing twice. `409 generation_conflict`,
`producer_conflict`, `not_indexed` and `403 forbidden` end the command with
the matching hint on stderr and exit 1; the previous generation stays active
and SCIP navigation is untouched. The JSON report lists the artifact, the
server state before and after (`indexed_sha`, `active_generation_before`,
`active_generation_after`), the publication (`expected_generation`,
`replace_producer`, `attempts`, the server's result) and `published: true`.

`graphnest graph status --repository-id 101` reads `GET /v1/repositories/{id}`
and the graph status with the publication preflight block. Credentials come
from `GRAPHNEST_TOKEN` or `GRAPHNEST_TOKEN_FILE`, or from the login stored by
`graphnest login` when neither is set.

#### Signing in

With the MCP OAuth server enabled (`GRAPHNEST_MCP_OAUTH`), `graphnest login`
signs a person in without an API token. It reads `GRAPHNEST_SERVER_URL` (and
`GRAPHNEST_CA_FILE`), checks the server's OAuth metadata, listens on a loopback
port (`127.0.0.1`, or `[::1]` when IPv4 is unavailable), registers a public
client named `graphnest CLI` for that redirect, prints the authorization URL and
opens it in the system browser. The consent page lists the `graph:write`
capability, which publication needs in addition to the repository publication
grant. The command waits for the browser up to `--timeout` (default `5m`), then
exchanges the code with PKCE (S256) and stores the login.

The login is a `0600` file under `graphnest/credentials/` in the user
configuration directory (`os.UserConfigDir`: `~/Library/Application Support` on
macOS, `$XDG_CONFIG_HOME` or `~/.config` on Linux, `%AppData%` on Windows), one
file per server origin. Every server command (`graph status`, `graph upload`,
`graph import codegraph`, `doctor`) uses it when neither
`GRAPHNEST_TOKEN` nor `GRAPHNEST_TOKEN_FILE` is set; those variables always take
precedence, and `login` prints a note when one is set. `doctor` reports which
credential it used. The CLI refreshes the access token with the refresh token
when it expires, so the grant lasts until it expires (30 days after consent) or
is revoked. Signing in again revokes the previous grant for that server.

`graphnest logout` revokes the stored refresh token (RFC 7009) and deletes the
file. If the server cannot be reached, the file is still deleted and the command
exits 1; disconnect `graphnest CLI` under **Account → Connected MCP clients**.
A machine without a browser (CI, a remote shell) keeps using an API token.

#### Checking an import environment

`graphnest doctor [--repo DIR] [--index FILE] [--repository-id N]` prints one
JSON document of read-only checks, each `ok`, `warn` or `fail`, and exits 1
when any failed: `git` runs, `repository` has a commit at HEAD, `index` is
readable (schema, producer version, `index_state`, counts), `producer-rules`
exist for the index's CodeGraph version, `index-state` is complete with no
`-wal`/`-shm` sidecar (a CodeGraph process may still hold the file; reads stay
consistent), `freshness` against HEAD, and `server`. The server check runs only
when `GRAPHNEST_SERVER_URL` is set; with `--repository-id` it compares the
server's `indexed_sha` with HEAD and reports whether the token may publish. It
never installs, indexes or writes anything, and never prints the token. Run it
before the first import and whenever an import is refused.

### Importing a Gortex export

`graphnest graph import gortex` converts the GraphML that
[Gortex](https://gortex.dev) writes into the v2 artifact and publishes it the
same way as `graph import codegraph`: same report, preflight and retry. The
flags are the same except that `--export` and `--prefix` replace `--index`.
Run it in a clean checkout of the commit GraphNest has indexed, in a directory
the Gortex daemon tracks (`gortex track DIR`). `--repo` may point anywhere
inside the checkout; the command works on the checkout's top level:

```sh
graphnest graph import gortex --dry-run --repo /path/to/checkout --repository-id 101
graphnest graph import gortex --repo /path/to/checkout --repository-id 101
```

Without `--export` the command runs `gortex export ROOT --format graphml --repo
NAME --no-progress --require-fresh`, where `ROOT` is the top level of the git
checkout that contains `--repo`, and streams the output into the import; the
export is not written to disk. `--require-fresh` makes Gortex wait for its graph
to catch up with the working tree, and the export fails if it does not. The
export counts against `--timeout` (default 2 minutes), so a large repository
needs a longer one; an export that overruns it is reported as
`gortex export did not finish within --timeout`. A failure is reported as
`gortex export failed:` with the first line of Gortex's error. With a checkout
that is already stale (see Freshness) and no `--dry-run`, the command refuses
before it runs the export.

`NAME`, the `repo_prefix`, is the `name` that `gortex repos --json` lists for
the entry whose path is `ROOT`, with symbolic links resolved on both sides. A
linked worktree of a tracked repository has no entry of its own: pass
`--prefix NAME` with the name of the repository, and Gortex exports that graph.
It is the tracked repository's graph and is not matched to the checkout: the
report's freshness detail says so, and file content is not compared.
`--producer-version` records the Gortex version, which the GraphML does not
carry; unless given, it is the first line of `gortex version --short` of the
`gortex` command on `PATH`, else `unknown`. The report's index path reads
`<gortex export>` when the command took the export itself. The producer is `gortex`, configuration `graphml`.

To import an export taken elsewhere or earlier, pass the file; Gortex is not
run then:

```sh
gortex export . --format graphml --repo NAME --require-fresh > graph.graphml
graphnest graph import gortex --export graph.graphml --repo /path/to/checkout --repository-id 101
```

`--export -` reads standard input. `--prefix NAME` selects one repository of an
export by `repo_prefix`; without it the only prefix is used, and several
prefixes fail with a list. Nodes and edges of other prefixes are ignored and
counted. `--producer-version` defaults to `unknown` here. The file is streamed.

The reader repairs the unescaped double quotes and `<` that Gortex 0.64 writes
in node, source and target ids (such as `CMD ["server"]`); a bare `&` goes to a
lenient XML decoder. It fails, naming the line, on an `<edge` tag with more
than one ` source="` or ` target="`, because the ids cannot be told apart.

**Freshness.** An export carries no file hashes, so content is not compared.
The import checks that `HEAD` of `--repo` is `--commit` (default `HEAD`) and
that no tracked file is modified or staged; otherwise the status is `stale` and
nothing is written or published and the command exits non-zero. A dry run
prints the report with status `stale` and exits 0. Nodes
whose path is not in the commit, such as untracked files Gortex indexed, are
dropped with their edges and listed under `not_in_commit`. A `fresh` status
means only that; with `--export` the export must come from this checkout with a fresh index.

**Nodes.** Each Gortex `file` node whose path is in the commit also becomes a
`File` with the SHA-256 of the blob at the commit.

| Gortex kind | Artifact kind |
| --- | --- |
| file, module, function, method, closure, interface, variable, constant, field, local, import, enum_member, builtin, table, column | same name |
| package | namespace |
| param | parameter |
| generic_param | type_parameter |
| type | by `type_flavor`: struct, class, interface, trait, enum, type_alias, component keep their name; newtype -> type_alias; message, table -> struct; other or absent -> class |
| unresolved, external | not nodes: unresolved references |
| any other kind (doc, string, image, fixture, migration, config_key, ...) | dropped |

`source_id` is the Gortex node id; `occurrence` is the first 24 hex characters
of a SHA-256 of it (full ids would push a repository the size of this one past
the 64 MiB upload limit), and a collision fails the import. `qualified_name`
is `search_qual_name`, `signature` is `signature` or else `search_signature`,
`documentation` is `doc`, `visibility` is verbatim, and the location holds
zero-based start and end lines.

**Relationships.**

| Gortex kind | Artifact relationship |
| --- | --- |
| contains, defines | contains |
| member_of, param_of | contains, reversed (Gortex points child -> parent) |
| annotated | decorates, reversed (Gortex points symbol -> annotation) |
| imports, references, calls, extends, implements, returns, instantiates, overrides | same name |
| re_exports | exports |
| typed_as | type_of |
| recvs | receives |
| renders_child | renders |
| reads_col, writes_col | reads_column, writes_column |
| reads, writes, captures, throws, spawns, sends, tests, composes, aliases, queries, arg_of, returns_to, value_flow | same name |
| any other kind (accesses_field, similar_to, co_change, provides, consumes, depends_on, ...) | dropped |

Edge and unresolved-reference `occurrence` is the first 24 hex characters of a
hash of kind, source, target or name, and line, followed by `:` and an ordinal
among facts with the same hash, assigned after a deterministic sort, so it does
not depend on input order. `origin` becomes `provenance`. The location path is
set only when the edge's file differs from its source node's file.

**Origin and confidence.** An edge whose `origin` is `speculative` is dropped,
also when its target is an `unresolved` or `external` stub, and counted as
`edge origin speculative`: Gortex hides that tier of best-guess dynamic-dispatch
edges unless the caller opts in. A numeric `confidence` is kept when it lies
within 0..1. An edge without one (or with one outside 0..1) gets the score
Gortex gives its provenance tier (`EdgeTierScore` in Gortex's
`internal/graph/edge.go`), by `origin` and, when the origin is absent or not in
the table, by the Gortex edge kind:

| `origin` | confidence |
| --- | --- |
| lsp_resolved | 1 |
| lsp_dispatch | 0.95 |
| ast_resolved | 0.9 |
| ast_inferred | 0.7 |
| text_matched | 0.4 |
| absent or unknown, kind value_flow | 0.85 |
| absent or unknown, kind arg_of or returns_to | 0.7 |
| absent or unknown, any other kind | 0.5 |

Edges that map to `contains` and `imports` are certain by construction and keep
no confidence, so no `min_confidence` filter cuts the containment tree or the
import list. Unresolved references carry no confidence.

An edge Gortex resolved by name only has confidence 0.5 or lower. A
`min_confidence` of 0.7 on file dependencies, impact and module aggregation
keeps what Gortex resolved from syntax or its language servers and drops
name-only matches. Gortex's language-server tier arrives after its first index,
so an export taken right after indexing has few `lsp_resolved` edges.

**Unresolved references.** An edge to an `unresolved` or `external` stub becomes
an unresolved reference of the source node, named after the stub and typed
with the relationship above. One from a stub or a dropped node, with a
reversed kind, or with an invalid name is dropped.

**Dropped facts.** `diagnostics.dropped` lists each reason with its count: node
kinds, edge kinds, edges with a dropped endpoint, nodes not in the commit,
other prefixes, and the rest of the rules above. A node whose id or name is too
long for the artifact is dropped. An optional attribute that is too long
(qualified name, signature, visibility, documentation, language, origin) or a
confidence or edge path that cannot be represented is left out of the kept
item, and its reason starts with `attribute omitted:`. `unresolved` and
`external` stubs that no edge references are ignored without a count.
`accesses_field` is dropped because Gortex derives it from `reads` and
`writes`. Containment stays a tree: every node has at most one
`contains` parent. Repeats of one parent and child (Gortex writes one `defines`
per redeclaration) collapse into the edge with the smallest line. With several
distinct parents the one kept is a non-file parent over a file, then the
smallest source occurrence, so the choice does not depend on input order. The
file's edge is skipped only when the other parent is kept; every edge removed is
counted.

**Limits.** Gortex records lines only, so locations have no columns. Nodes and
edges carry no metadata extensions: the 4 MiB metadata budget of an artifact
cannot hold per-node metadata at this scale. A repository has one published
generation, so a Gortex graph replaces a CodeGraph one only with
`--replace-producer`.

## Web console

`graphnest-server` serves the browser console at `/`, `/repositories`,
`/supply-chain` (inventory, Licenses at `/supply-chain/licenses`, Dependency
graph at `/supply-chain/graph`), `/admin`, `/connect` (MCP client setup), and
`/account` ([ADR-0018](adr/0018-react-shadcn-web-console.md)). The build is embedded in the
application image, so there is nothing to deploy or configure separately.
`Dockerfile.offline` copies the build context instead of building the console;
run `make ui` (Node 26.10.0) before building it. A server built without the
console answers these routes with `503`.

HTML responses carry `script-src 'self'` (no inline script, no `eval`) and
`style-src 'self' 'unsafe-inline'`, with `default-src 'none'`,
`connect-src 'self'`, `frame-ancestors 'none'`, and the usual no-sniff,
referrer, and permissions headers. Hashed files under `/assets/` are cached as
immutable; HTML is `no-store`.

## Dependencies & Licenses inventory

The supply-chain inventory ([ADR-0017](adr/0017-supply-chain-inventory.md))
is disabled by default. Enable it centrally on `graphnest-server` in durable
mode; ordinary repositories need no workflow or configuration file.

| Variable | Default | Meaning |
| --- | --- | --- |
| `GRAPHNEST_SUPPLY_CHAIN` | `false` | Enable routes, the `/supply-chain` console views, the scheduler, and collection workers. Requires `GRAPHNEST_DATABASE_URL`. |
| `GRAPHNEST_SUPPLY_CHAIN_INTERVAL` | `24h` | Scheduled refresh interval per repository stream (minimum `1m`). A stream is due when its last attempt is older than this; new jobs receive up to 10% jitter. `collection: stale` is reported after twice this interval. |
| `GRAPHNEST_SUPPLY_CHAIN_WORKERS` | `1` | Collection workers per server process (maximum 8). Each leases one job at a time. |
| `GRAPHNEST_SUPPLY_CHAIN_MAX_DOCUMENT_BYTES` | `16777216` | Maximum SBOM export size (whole HTTP body, maximum 256 MiB). Larger exports record `too_large`. |
| `GRAPHNEST_SUPPLY_CHAIN_MAX_COMPONENTS` | `50000` | Maximum packages per document (maximum 500000). |
| `GRAPHNEST_SUPPLY_CHAIN_RETAIN_SNAPSHOTS` | `10` | Snapshots kept per repository stream in addition to the current one and any snapshot referenced by a policy result, decision, or conclusion; `0` disables pruning. Unreferenced documents are removed with their last snapshot. |

GitHub permissions: the GitHub App needs `Contents: read` on the repository,
the same permission indexing already requires. The collector calls only
`GET /repos/{owner}/{repo}/dependency-graph/sbom` on the configured API
endpoint with the installation token; no other outbound traffic is produced,
and no registry, license, or SBOM URL from a document is ever dereferenced.
Custom CAs and secret files are the existing `GRAPHNEST_GITHUB_*` settings.

Job lifecycle: the scheduler runs on the reconciliation tick and enqueues at
most one queued job per repository stream. A manual refresh
(`POST /v1/supply-chain/repositories/{id}/refresh`, administrator) raises that
job's priority or creates one and returns `202` immediately. Workers lease
jobs for two minutes with `for update skip locked`, renew the lease during the
fetch, and publish in one transaction fenced by the lease owner and a
monotonic fence, so a worker that lost its lease cannot overwrite a newer
publication. Retryable outcomes (`rate_limited`, `transient`, `error`) back off
exponentially (1m, 4m, 16m, ... up to 1h, or `Retry-After` when longer) for at
most five attempts; `forbidden`, `not_found`, `malformed`, `too_large`, and
`unavailable` fail the job immediately. Leases expired by a crash are reaped to
`queued` or `failed` on worker start and each idle loop. Every attempt is a
row in `supply_chain_collections`; a failure never changes the stream's latest
snapshot.

Interpreting outcomes: a `403` is `rate_limited` only when GitHub's
`X-RateLimit-Remaining: 0`, `Retry-After`, or a `429` says so; otherwise it is
`forbidden`, and a `404` is `not_found`. Neither proves the dependency graph is
disabled; the operator message lists the possible causes (dependency graph
disabled, no installation access, unsupported GitHub version).

Recovering a failed collection: fix the cause (enable the dependency graph,
grant the installation access, raise the size limit), then request a manual
refresh. A `projection_error` on a collection means the snapshot published but
the compatibility projection into SCIP package mappings failed; the inventory
is intact and the projection is rebuilt by the next successful collection.

Disabling: set `GRAPHNEST_SUPPLY_CHAIN=false` (or unset it) and restart the
server. Routes and the page disappear, workers stop, and existing
`supply_chain_*` tables are left in place. Backup and restore follow the
PostgreSQL policy for other durable state; documents are stored inline
(`supply_chain_documents.body`), so database size grows with the number of
distinct SBOM exports retained. Retention runs on the scheduler tick: it
keeps the newest `GRAPHNEST_SUPPLY_CHAIN_RETAIN_SNAPSHOTS` snapshots per
stream plus every snapshot a review record refers to, trims failed collection
attempts beyond the newest 50 per stream, and removes finished jobs after 30
days. Repository removal or a revoked installation removes inventory
visibility immediately through the authorization queries and cascades the
rows; shared registry evidence (which is not repository data) is retained.

Metrics: `graphnest_supply_chain_collections_total{outcome}`,
`graphnest_supply_chain_collection_duration_seconds{outcome}`,
`graphnest_supply_chain_queue_depth{state}`,
`graphnest_supply_chain_enrichment_total{outcome}`, and
`graphnest_supply_chain_enrichment_duration_seconds{outcome}`. Labels use
fixed vocabularies; no repository or component identity is exported.

### License enrichment routes

GitHub exports carry no license data. Exact-version license evidence comes
only from registry routes you configure; with none configured, GraphNest
produces no license traffic at all and components show only the producer's
(usually `NOASSERTION`) declaration.

| Variable (per ecosystem `NPM`, `NUGET`, `MAVEN`) | Meaning |
| --- | --- |
| `GRAPHNEST_SUPPLY_CHAIN_REGISTRY_<ECO>_URL` | HTTPS registry root, without credentials, query, or fragment. npm: the registry root (`https://npm.example/`); NuGet: the V3 flat container (`https://nuget.example/v3-flatcontainer/`); Maven: the repository root (`https://maven.example/repository/public/`). |
| `..._TOKEN_FILE` | Optional bearer token secret file (regular file, at most 64 KiB). |
| `..._BASIC_FILE` | Optional `user:password` secret file; mutually exclusive with the token file. |
| `..._CA_FILE` | Optional PEM bundle appended to the system roots for this route. |
| `..._ALLOW_PRIVATE` | `true` to permit a registry that resolves to a private, loopback, or link-local address (internal mirrors). Default `false`; cloud metadata ranges stay blocked regardless. |
| `..._NAMESPACES` | Optional comma-separated npm scopes / Maven groupId prefixes / NuGet id prefixes this route may answer for; anything else is rejected without a request. |

One route per ecosystem. A package the route does not know is recorded as
`not_found` at that route; GraphNest never retries it against a public
registry, so a private-registry deployment cannot leak package names. Requests
are pinned to the route's origin and base path (redirects elsewhere are
rejected), bodies are bounded after decompression (4 MiB), and credentials are
attached only to the route's own origin. Registry requests honour
`HTTPS_PROXY`/`NO_PROXY` like the GitHub client; the private-address policy is
applied to the route host, not to the proxy. A TLS-intercepting proxy needs
its CA in `..._CA_FILE`.

What each resolver reads and how it records it:

- **npm**: `GET {root}/{name}/{version}` for the exact version only, never
  dist-tags or the packument's `latest`. A string `license` is parsed as an
  SPDX expression; `SEE LICENSE IN <file>` is recorded as a license-file
  reference; legacy `{type,url}` objects and `licenses` arrays are kept as
  legacy metadata (an array of names has no SPDX AND/OR meaning and stays
  unparsed); `UNLICENSED` stays `unlicensed`. A document naming a different
  version is rejected.
- **NuGet**: the exact-version `.nuspec` from the flat container; the
  `.nupkg` is never downloaded. `<license type="expression">` is parsed,
  `<license type="file">` is a file reference, and a legacy `<licenseUrl>`
  alone is recorded as a URL, not a concluded license.
- **Maven**: the exact-version POM. `<licenses>` are names and URLs, not SPDX
  expressions; only unambiguous names (Apache 2.0, MIT, BSD, EPL, LGPL, MPL,
  ISC, CDDL, Unlicense, CC0, GPL-2.0 with Classpath) are normalized, and a
  name that is already a valid SPDX expression parses as such. Several
  `<license>` elements are kept as a list without invented structure. Missing
  `<licenses>` are inherited through `<parent>` on the same route only, at
  most eight levels, with cycle detection and bounded `${property}`
  expansion; anything unresolved stays `no_license_metadata`. Repository
  declarations inside POMs are never followed.

Evidence rows are immutable and carry the raw value, parse status, normalized
expression, unknown terms, resolver version, SPDX License List version
(3.27.0), content hash, fetch time, and outcome. A re-fetch that yields the
same facts is a new observation flagged as a duplicate; a change is a new
row. Negative results (`not_found`, `no_license_metadata`, `unavailable`)
expire after 24 hours and are retried; an outage keeps the earlier resolved
evidence visible with its age rather than replacing it with "no license".

Assessments are derived per occurrence from the producer's declaration and
the latest evidence per route: `resolved` (registry expression, consistent),
`declared` (only the producer's expression parsed), `conflict` (structurally
different expressions, or an expression against `UNLICENSED`/`NONE`),
`unlicensed`, `unknown` (nothing parseable), `pending`, or `not_applicable`.
An assessment is evidence, not approval; the review workflow records
conclusions and decisions separately.

Lookups are queued when a snapshot is published and, at every server start,
for every stream's current snapshot, so a route configured after inventories
exist is consulted for them without waiting for the exports to change.
Coordinates with a queued job or fresh evidence are skipped, so the start-up
pass is idempotent.

### Standards-based imports

`POST /v1/supply-chain/imports?repository_id=<github id>&subject=<source|artifact>&label=<stream label>`
accepts SPDX 2.3 JSON (`application/spdx+json`) and CycloneDX 1.6 JSON
(`application/vnd.cyclonedx+json`); `application/json` is accepted and the
format is detected from the document itself. Other formats and schema
versions (SPDX 2.2, CycloneDX 1.5, XML, tag-value) are rejected with
`415 unsupported_format`; GraphNest does not claim universal SBOM
compatibility. Each `(subject, label)` pair is its own stream
(`import:source:ort`, `import:artifact:syft-image`), separate from the GitHub
observation, so a container SBOM never replaces the repository's GitHub
snapshot and an older artifact upload never becomes the current source
inventory.

Permission: administrators may import into any authorized repository. Other
principals need a repository-scoped upload grant
(`PUT /v1/supply-chain/upload-grants` by an administrator, keyed by the
principal's subject). A grant never widens read access. Quota: 100 imports
per repository per 24 hours, counting rejected attempts. Identical bytes into
the same stream are idempotent (`repeated: true`). Documents are bounded by
`GRAPHNEST_SUPPLY_CHAIN_MAX_DOCUMENT_BYTES` and `..._MAX_COMPONENTS`.

Trust boundaries: the authenticated uploader is recorded on the snapshot
(`uploaded_by`) separately from the tool the document names, which is only
the document's own claim; a `Tool: ORT` string grants nothing. An optional
`subject_revision` (40-hex commit) is recorded as `producer_asserted`, never
`verified`. Download locations, license URLs, and external document
references inside uploads are never dereferenced.

What is and is not carried: original bytes are always preserved and
downloadable. From SPDX, GraphNest normalizes packages, versions, purls,
checksums, suppliers, declared/concluded license values (verbatim), and every
relationship with its direction. From CycloneDX, it flattens nested
components (with `CONTAINS` edges), keeps `dependencies` as `DEPENDS_ON`,
hashes, suppliers, purl qualifiers, and license choices as the format carries
them: one `expression` or SPDX `id` verbatim; a `name`/`url` as a name or
URL; several license objects as a semicolon list (CycloneDX defines no
AND/OR meaning for them, so none is invented). CycloneDX component
`evidence` (license findings, copyright, file occurrences), inline license
text, ORT's per-file scan results and curations, and Syft's file catalog stay
only in the stored original and are flagged by coverage warnings
(`evidence_not_carried`, `license_text_inline`). GraphNest has no native
ScanCode or Code Insight adapter; it imports what those tools export in the
two supported formats.

Producer examples (each writes a supported format; the fixtures under
`test/fixtures/supplychain/` are sanitized shapes of these outputs):

```sh
# Syft: CycloneDX 1.6 JSON of a built image (artifact subject)
syft registry.example.internal/acme/widgets:1.4.2 -o cyclonedx-json@1.6 > widgets-image.cdx.json
curl --fail-with-body -X POST "https://graphnest.example/v1/supply-chain/imports?repository_id=101&subject=artifact&label=syft-image" \
  -H "Authorization: Bearer $GRAPHNEST_TOKEN" -H 'Content-Type: application/vnd.cyclonedx+json' --data-binary @widgets-image.cdx.json

# ORT: SPDX 2.3 JSON report of the analyzed source tree (source subject)
ort report -i analyzer-result.yml -o reports -f SpdxDocument -O SpdxDocument=outputFileFormats=JSON
curl --fail-with-body -X POST "https://graphnest.example/v1/supply-chain/imports?repository_id=101&subject=source&label=ort&subject_revision=$GITHUB_SHA" \
  -H "Authorization: Bearer $GRAPHNEST_TOKEN" -H 'Content-Type: application/spdx+json' --data-binary @reports/bom.spdx.json
```

### Review workflows and policies

Three record kinds stay separate: a **conclusion** corrects license evidence
(stored as immutable `human` evidence that overrides, but never deletes,
automated evidence; disagreement stays visible in the assessment's conflict
detail); a **policy result** applies one versioned policy to one occurrence;
a **decision** approves or rejects usage of exact coordinates in one
repository, or grants an exception with an expiry within a year. Every
decision records the reviewer, reason, usage context, policy version and
verdict, and the assessment evidence fingerprint it was made against. A newer
record supersedes the previous one; nothing is edited, and
`supply_chain_review_events` is append-only.

Optimistic concurrency: the review queue (`GET /v1/supply-chain/review/queue`)
hands out each occurrence's `basis` fingerprint, and conclusions/decisions
must echo it back; a changed basis is refused with `409 stale_basis`, so a
reviewer cannot approve evidence they have not seen. When evidence changes
after a decision, or an exception expires, the occurrence returns to the queue
with the reason and history reports `current_stale`. Re-evaluation runs in the
background every minute and retains historical results.

Permissions: reading the queue and history needs only repository read access;
recording conclusions and decisions needs a repository-scoped review grant
(`PUT /v1/supply-chain/review/grants`, administrator-only; reviewers cannot
grant themselves) in addition to read access; creating or activating policies
(`POST /v1/supply-chain/policies`) is administrator-only. No pretend legal
policy ships: the embedded policy is labelled `kind: example` and is installed
only on request; `unknown_handling` must be `review_required` or
`prohibited`, never approve. Policies are evaluated over the SPDX expression
tree (AND takes the worst operand, OR the best, `WITH` pairs are their own
terms and are never approved by their base license); an acceptable OR branch
is reported, but choosing it is a separate recorded decision. Verdicts are
`approved`, `prohibited`, `review_required`, or `unknown` and are not legal
advice or release gates.

### MCP tools

With the module enabled, `/mcp` exposes three read-only tools through the
same authorized services as REST: `search_dependency_inventory`,
`find_component_repositories`, and `inspect_component_license`. Responses
include snapshot IDs, provenance, scope, and truncation, and state that
package, license, and evidence content is untrusted data. There are no
approval, import, or refresh tools over MCP.

Derived export: `GET /v1/supply-chain/exports/{id}/derived.spdx.json` returns
an SPDX 2.3 JSON document created by GraphNest that links the preserved
original by URL and SHA-256 and adds assessments as `licenseComments` only
(`licenseConcluded` is always `NOASSERTION`). It is validated with
GraphNest's own reader before it is served and is never presented as the
producer's document. `GET /v1/supply-chain/exports/{id}/components.csv` is
the tabular equivalent with provenance columns and formula-safe cells.

## Break-glass administrator recovery

SSO remains the primary sign-in method. Use the offline command only when an
authorized operator has direct access to the same PostgreSQL database used by
every server replica:

```sh
export GRAPHNEST_DATABASE_URL='postgres://...'
docker run --rm -it --network <database-network> \
  --env GRAPHNEST_DATABASE_URL \
  "$GRAPHNEST_APPLICATION_IMAGE" \
  graphnest-admin break-glass set-password recovery-admin
```

Use the same digest-pinned application image deployed by the server and a
network path to its PostgreSQL database. The command reads and confirms the
password from `/dev/tty`; without a usable TTY it accepts exactly two
newline-delimited standard-input values. Do not put the password in arguments,
environment variables, files, shell history, or logs. It creates only a local
administrator, or rotates that same eligible account, forces password
rotation, revokes its sessions and API tokens, and records
`break_glass_password_set`.

Creating the credential does not expose local login. An external-provider outage never
enables it automatically. Set `GRAPHNEST_BREAK_GLASS_ENABLED=true` (Compose) or
`breakGlass.enabled=true` (Helm) only for the recovery window, apply the
configuration, and wait for every replica to restart. All replicas must share
the same PostgreSQL database, which holds throttles and sessions. The first
sign-in must use `/auth/local/rotate`; it replaces the operator password,
clears forced rotation, revokes older sessions and API tokens, and issues a
new session.

After external sign-in is restored, first verify OIDC or GitHub OAuth sign-in.
If the recovery account must remain, rerun `graphnest-admin` to replace its
password and revoke its
credentials; otherwise suspend it through identity administration and revoke
its credentials. Set the Compose switch to `false` or Helm
`breakGlass.enabled=false`, apply the configuration, and verify
`/v1/auth/config` reports `break_glass:false` on every replica before closing
the incident. Configuration is read only at process startup, so a partial
rollout can temporarily leave different route availability across replicas.

Security audit events record bounded actor, target, authentication method,
operation, outcome, request ID, and creation time fields. API token events
also record the token kind (`ordinary`, `delegated`, `delegation_only` or
`inventory_only`). They never store passwords, session tokens, request
bodies, or OIDC claims. The API returns a
bounded newest-first page and reports truncation; this release has no automatic
audit-retention or deletion mechanism, and the database trigger rejects updates
deletes, and truncation. Operators must account for that growth in PostgreSQL
retention and backup policy.

## Service credentials for CI upload brokers

A broker service (for example a GitHub App that hands each CI job a
single-repository SCIP upload token) authenticates to GraphNest with an
administrator API token and calls `POST /v1/admin/api-tokens`. Ordinary
administrator API tokens carry an explicit repository ceiling and may only
delegate inside it, so such a broker credential silently stops covering
repositories onboarded after it was minted; delegation for those returns 403.

Use a **delegation-only** token for the broker instead. Mint it as an
interactive administrator (session or OIDC sign-in; never from another API
token) with `POST /v1/account/delegation-tokens`, optionally passing
`expires_at`. The token:

- has no repository ceiling and needs no re-widening as repositories are
  onboarded;
- may delegate a one-hour, narrowed token for any repository that is enabled,
  not archived, and on an active installation; a request naming any other
  repository is refused as a whole, so the response does not enumerate
  repositories;
- mints children that cannot delegate again, so a leaked job token expires
  within the hour instead of renewing itself after the broker is revoked;
- is refused by every other endpoint: it cannot search, read, upload, list or
  revoke tokens, or manage OAuth grants. A leaked broker credential therefore
  yields only the ability to mint short-lived single-repository tokens until it
  is revoked.

Revoke it like any other token from the owner's session
(`DELETE /v1/account/api-tokens/{id}`); it is listed with
`"delegation_only": true`. The token is tied to the owner's administrator
role: if the owner is demoted, the token stops authenticating altogether
rather than degrading into an ordinary token over the owner's grants. Prefer a
dedicated local service user as the owner so revoking a person's access never
disables the broker.

## Service credentials for repository inventory workers

A worker that acts on every onboarded repository (for example one that
generates a SCIP index for each of them) first has to learn which repositories
exist and which commit each is indexed at. Neither credential above can tell
it. An ordinary administrator API token names its repository ceiling when it
is minted, so a repository onboarded later is missing from its
`GET /v1/repositories`. A delegation-only token is refused there.

Use an **inventory-only** token for the listing. Mint it as an interactive
administrator (session or OIDC sign-in; never from an API token of any kind)
with `POST /v1/account/inventory-tokens`, optionally passing `expires_at`, or
on the Account page of the console. The token:

- has no repository ceiling: `GET /v1/repositories` returns every repository
  an administrator session sees, including repositories onboarded after the
  token was minted. Follow `next_cursor` while `truncated` is true;
- may also read `GET /v1/repositories/{id}` (or `/v1/repositories/{id}/status`)
  for a listed repository. The listing reports `scip_status` and
  `graph_status` as `unknown`; this request resolves them and adds
  `scip_commit`, `graph_commit` and `graph_producer`;
- cannot delegate, and is refused with 403 by every other endpoint: it cannot
  search, read files, read or upload SCIP indexes and graphs, call `/mcp` or
  an admin route, mint, list or revoke tokens, or manage OAuth grants. A
  leaked worker credential therefore shows, for every active repository
  (private ones included), its name, web URL, branch, commit SHAs, size and
  index state (status, error code, last index time, search node ID) until it
  is revoked, and no repository content.

The listing contains active repositories only. A repository that is disabled,
archived, or on an installation that is not active is left out for every
caller, administrators included, rather than marked. A worker never has to
tell such repositories apart: one that is no longer listed is no longer to be
worked on. Each entry carries `indexed_sha`, the commit a SCIP upload must
name, and `size_bytes`, the size GitHub last reported (omitted while it has
reported none), for ordering work by repository size.

The token does not upload. Pair it with a delegation-only token from the
previous section: the worker lists with the inventory-only token, asks
`POST /v1/admin/api-tokens` with the delegation-only token for a one-hour
token restricted to the repository it is about to index, and uploads with
that. Neither long-lived credential reads repository content, and neither can
mint the other.

Revoke it like any other token from the owner's session
(`DELETE /v1/account/api-tokens/{id}`); it is listed with
`"inventory_only": true`. Another administrator can end it with
`POST /v1/admin/users/{id}/revoke-credentials`, which revokes every credential
of the owner, a delegation-only token included. The token is tied to the
owner's administrator role in the same way as a delegation-only token: if the
owner is demoted, suspended, or deleted, it stops authenticating altogether
(401) rather than degrading into an ordinary token over the owner's grants.
That does not revoke it: it works again once the owner is restored, so revoke
it as well when it must not come back. Prefer a dedicated local service user
as the owner so revoking a person's access never disables the worker.

## Production control gates

Treat the following as deployment prerequisites, not settings supplied by this
repository:

- During every break-glass window, publish `/auth/local` and
  `/auth/local/rotate` only through a trusted edge. Configure that edge to
  derive a real client address from its trusted proxy chain and rate-limit both
  routes by it. Never trust `Forwarded` or `X-Forwarded-*` supplied by an
  arbitrary peer; GraphNest itself throttles the connection peer address.
- Before allowing a `v*` release tag, enable GitHub protected-tag rules, or
  require reviewers on the release environment that publishes the release.
  Confirm the live repository rule or environment gate; the checked-in release
  workflow validates signed tags but cannot enforce either GitHub setting.
- Enable Helm external egress isolation only after a reviewed, current allow
  list covers PostgreSQL and GitHub CIDRs and the DNS resolver path. When OIDC
  is enabled, it must also cover the configured identity-provider CIDRs for
  discovery, JWKS, and token requests. The chart takes PostgreSQL, GitHub, and
  conditional identity-provider CIDRs plus DNS namespace/pod selectors; record
  the DNS resolver CIDRs with that review where the cluster policy/CNI requires
  them. Confirm the installed CNI enforces `NetworkPolicy` and verify the
  rendered allow list against the live endpoint addresses before rollout.

## Optional OIDC operations

Permit server egress only to the configured IdP discovery, JWKS, and token
endpoints. The callback is `/auth/oidc/callback`; `GRAPHNEST_PUBLIC_URL` is the
authoritative HTTPS origin. Browser clients send same-origin credentials. Unsafe
session requests require that exact Origin, and GraphNest persists no refresh
tokens.

## Optional GitHub OAuth operations

GitHub OAuth requires durable PostgreSQL, an HTTPS `GRAPHNEST_PUBLIC_URL`, and
both `GRAPHNEST_OAUTH_GITHUB_CLIENT_ID` and
`GRAPHNEST_OAUTH_GITHUB_CLIENT_SECRET_FILE`. The secret must be a non-empty
regular file mounted read-only; there is no plaintext secret variable. Both
absent disables this provider and either one alone is a startup error. Use a
dedicated GitHub OAuth App for each environment and register exactly
`<GRAPHNEST_PUBLIC_URL>/auth/oauth/github/callback` as its callback URL. GitHub
OAuth may run alone or beside OIDC; the combined browser list puts OIDC first.
With neither browser provider, browser sign-in is unavailable but bearer REST
and MCP credentials remain supported. Local break-glass requires either
external provider, never enables automatically, and recovery must verify an
external login before closure.

OAuth derives its authorization/token endpoints from `GRAPHNEST_GITHUB_WEB_URL`
and its user endpoint from `GRAPHNEST_GITHUB_API_URL`; it reuses their existing
GitHub egress, `GRAPHNEST_GITHUB_CA_FILE`, timeout, and redirect policy. Do not
add OAuth-specific endpoint, CA, or network-policy controls. GitHub Enterprise
Server OAuth is explicitly unverified. This OAuth App is only browser identity:
the separate GitHub App remains the repository credential. The request sends
no scope; granted scope is rejected. The access token is used only once for
the authenticated-user request, then is neither persisted nor refreshed.

Replace the mounted client-secret file and restart every server replica to
rotate it or revoke a compromised client; configuration and secrets are read at
process startup. Revoke the OAuth App credential at GitHub as appropriate, then
complete the restart. MCP has no browser OAuth mode and rejects session cookies;
use a bearer token for `/mcp`.

### GitHub-derived access

`GRAPHNEST_OAUTH_GITHUB_ACCESS_SYNC=true` (Helm
`server.sso.githubOAuth.accessSync=true`) replaces SCIM provisioning with
GitHub's own permission model. It requires GitHub OAuth and changes two
things:

- The OAuth client must be the **GitHub App's own OAuth credential** (the
  client ID and secret shown on the App's settings page), not a separate OAuth
  App, and "Request user authorization (OAuth) during installation" may stay
  off. GraphNest cannot verify this pairing; a foreign OAuth client simply
  yields no installations and therefore no access.
- After `GET /user`, the same one-time token calls `GET /user/installations`
  and, for every installation of the configured `GRAPHNEST_GITHUB_APP_ID`,
  `GET /user/installations/{id}/repositories`. The result is exactly the
  repositories GraphNest indexes that this user can already reach on GitHub.
  Any failure or over-bound response denies the login rather than narrowing
  or widening access.

On a successful sign-in GraphNest creates the user on first use with
`source=github`, `externalId` `github:<issuer>:<numeric-id>`, and the GitHub
login as user name (suffixed with the numeric ID on a collision), updates the
display name, and atomically replaces that user's GitHub-derived grants. Direct
administrator or repository grants set through the admin API are kept separate
and still apply. Suspending the user in GraphNest denies subsequent logins.
SCIM and local users are never taken over by this path.

Access revoked on GitHub takes effect at the user's next sign-in, bounded by
`GRAPHNEST_SSO_SESSION_TTL` and `GRAPHNEST_SSO_SESSION_IDLE`; shorten them when
that window is too long. Grant the first administrator by user ID:
`PUT /v1/admin/users/{id}/access` with `direct_administrator: true` from a
bootstrap credential, or the offline `graphnest-admin` break-glass account.

### MCP OAuth authorization server

`GRAPHNEST_MCP_OAUTH=true` (Helm `server.sso.mcpOAuth.enabled=true`) turns
GraphNest into an OAuth 2.1 authorization server for MCP clients so tools such
as pi, OpenCode, Claude Code or Cursor connect to `/mcp` with no configured
secret. It requires a browser sign-in provider (OIDC or GitHub OAuth) and the
durable store.

Flow: an unauthenticated `/mcp` request receives `WWW-Authenticate: Bearer
resource_metadata=".../.well-known/oauth-protected-resource"`; the client reads
that and `/.well-known/oauth-authorization-server`, registers itself at
`POST /oauth/register` (public clients only, PKCE S256 mandatory, loopback
`http://127.0.0.1:<any port>` or `https://` redirect URIs), and opens
`/oauth/authorize` in the browser. GraphNest signs the user in through the
configured provider when needed and then renders a **consent page** naming the
client and its loopback redirect; the user must click Allow. The code is
exchanged at `POST /oauth/token` for an access token valid **up to one hour** and a
refresh token; the grant itself expires **30 days** after consent and every
refresh rotates both tokens. `expires_in` reports the remaining token lifetime,
capped by the grant expiry. Every consumed refresh-token hash is retained for
the grant's lifetime. Presenting any consumed token again 30 seconds or more
after its rotation revokes the whole grant and records
`oauth_grant_reuse_detected`. Before that deadline, a consumed token still
returns `invalid_grant`, but does not revoke the grant. The grace window does
not replay or recover a successful refresh response: if that response is lost,
the client must authorize again because only token hashes are retained.

Each browser authorization has a public 64-character `request_id` and a
request-specific `__Host-graphnest_oauth_req_<request_id>` secret cookie, so
multiple tabs may sign in and decide consent independently. The provider
callback resumes only the exact `request_id` supplied by GraphNest; malformed
or altered continuations require restarting that authorization.

Access tokens (`gno_…`) carry the user's repository read access, including
GitHub-derived grants, without administrative privileges. They authenticate
`/mcp` and the routes the `graphnest` CLI calls (`GET /v1/repositories`,
`GET /v1/repositories/{id}`, `POST /v1/graph/uploads` and
`GET /v1/graph/repositories/{id}/status`), and cannot create or manage
credentials. Publishing a graph also needs the `graph:write` scope and the
repository publication grant; tokens without the scope can read but never
publish. Users see and disconnect
clients under **Account → Connected MCP clients** at `/account`
(`GET`/`DELETE /v1/account/oauth-grants`); administrators' "revoke
credentials" also revokes grants. `graph:write` is the only scope enforced, and
the consent page lists it when requested; other `scope` values are still
accepted, persisted and echoed but ignored. `scopes_supported` in the metadata
stays empty.

With `GRAPHNEST_OAUTH_GITHUB_ACCESS_SYNC`, every new authorization requires a
fresh GitHub sign-in, including users with an existing GraphNest session. Each
grant stores the user's GitHub
token encrypted with AES-256-GCM under `GRAPHNEST_MCP_OAUTH_KEY_FILE` (32
bytes unchanged, with no trailing newline; required in that combination) and every refresh queries GitHub before
rotating. A successful repository snapshot commits atomically with the token
rotation, so repository access removed on GitHub disappears from agents within
the hour without a browser round-trip. A rejected, expired, or missing stored
credential returns terminal `invalid_grant` and atomically revokes only that MCP
OAuth grant and clears its ciphertext; the user's shared GitHub-derived grants
are unchanged. If the revocation cannot be persisted, refresh returns HTTP 503
without changing the grant, so the same refresh token can retry the revocation.
GitHub outages and rate limits leave the credential and grants unchanged and do
not prevent token rotation. Refresh waits at most two seconds for this GitHub
synchronization. Revoking a new grant after encrypted-token storage
fails has a separate ten-second cleanup budget.
Unreadable stored GitHub credentials make refresh return HTTP 503 without
rotating tokens or changing grants. Restore the original encryption key or
authorize the client again.
Expired authorization requests, week-old dead grants and clients idle for 90
days are swept by the periodic cleanup.

PostgreSQL shares fixed one-minute request budgets across server replicas:
registration and authorization each allow 10 requests per source IP and 100
across the deployment;
token exchange and revocation each allow 60 per source and 1,000 across the
deployment. Registration also has an atomic deployment-wide cap of 10,000
clients. Limits return HTTP 429;
an unavailable limiter returns HTTP 503. Source limits use the socket peer IP,
ignoring forwarded headers, so clients behind the same ingress proxy share a
source budget. Idle-client cleanup releases registration capacity.

Migration 025 extends the shared budgets to `/oauth/authorize`; migration 024
added `/oauth/revoke`. Unknown, wrong-client and already-revoked tokens still
return HTTP 200 when within budget, but only a newly revoked grant records a
successful revocation audit.
Disconnecting a client through the account UI also records a revocation audit.

Migration 022 revokes grants already rotated by earlier MCP OAuth builds,
because their discarded token history cannot be recovered. Those clients must
authorize again; unrotated grants remain valid.

Not supported by design: confidential clients, `client_credentials`
(services keep using API tokens and `POST /v1/admin/api-tokens` delegation),
remembered consent, and client-ID metadata documents. The provider-token
hand-off is process-local: the GitHub callback, consent POST, and the MCP client's
code exchange must reach the same replica. Browser-cookie affinity alone does
not cover the client's exchange. Use one server replica or route the entire
flow consistently; the Helm chart refuses more than one replica when MCP OAuth
and GitHub access sync are both on. A missing hand-off fails code exchange and
requires fresh authorization; it never issues an access-synced grant without
GitHub credentials.

### GitHub.com smoke and negative procedure

1. Use a public HTTPS origin and create a dedicated GitHub.com OAuth App for
   that environment. Set its homepage to the public origin and its callback to
   `<GRAPHNEST_PUBLIC_URL>/auth/oauth/github/callback`.
2. Place the OAuth client secret in a read-only regular file. Configure
   `GRAPHNEST_DATABASE_URL`, `GRAPHNEST_PUBLIC_URL=https://<public-host>`,
   `GRAPHNEST_OAUTH_GITHUB_CLIENT_ID`, and
   `GRAPHNEST_OAUTH_GITHUB_CLIENT_SECRET_FILE`; retain the existing GitHub web,
   API, egress, and CA configuration. Restart every server replica.
3. Obtain the test account's numeric ID without using its mutable login name:
   `curl --fail-with-body https://api.github.com/user -H "Authorization: Bearer $GITHUB_TOKEN" | jq .id`.
   Provision an active SCIM user with `externalId` exactly
   `github:https://github.com:<numeric-id>`, then grant it access to a known
   repository.
4. `curl --fail-with-body https://<public-host>/v1/auth/config` must list the
   GitHub provider; with OIDC also enabled, it must follow OIDC. In a new
   browser session, choose **Sign in with GitHub**, complete GitHub.com login,
   and confirm `GET /v1/auth/session` returns `{"method":"oauth"}`. Search
   and read an authorized repository, then `POST /auth/logout` and confirm the
   session no longer authenticates requests.
5. Repeat the browser flow with an unprovisioned user, an inactive SCIM user,
   and a user with a wrong `externalId`; each must be denied. Cancel consent to
   confirm denial is safe, replay the callback URL to confirm rejection, send a
   browser session cookie to `/mcp` without bearer credentials to confirm 401,
   and, when enabled, complete an OIDC login as well to confirm simultaneous
   providers remain distinct.

## Optional SCIM operations

Publish only the HTTPS `<GRAPHNEST_PUBLIC_URL>/scim/v2` endpoint and configure
`GRAPHNEST_SCIM_TOKEN_FILE` from a read-only secret mount. Use a dedicated
high-entropy token; it cannot access REST, MCP, or admin APIs. The OIDC link
claim must exactly equal each SCIM user's `externalId`.

Supported reconciliation filters are Users `id`, `userName`, or `externalId`
and Groups `id`, `displayName`, or `externalId`, all with `eq`. PATCH accepts
user `active`, `userName`, `displayName`, `name`, and `emails`; group PATCH
accepts `members` and `members[value eq "USER_ID"]`. Limits are 1 MiB per
body, 8 KiB per query, 16 KiB per URL, 100 PATCH operations, and the configured
maximum result count.

Rotate the token by replacing the mounted secret and restarting every server
replica; the process reads it only at startup. Deactivation and deletion deny
existing sessions and API tokens on their next request. Bulk, sorting, ETags,
passwords, `/Me`, `/.search`, root search, enterprise extensions, custom
schemas/resources, roles, and entitlements are unsupported.

See [Archive ingestion and PostgreSQL graph migration](migrations/archive-postgres-graph.md)
before upgrading a deployment that used Git mirrors, persistent worktrees, or
the former graph topology.

## Kubernetes chart boundary

Releases publish multi-architecture images and an OCI chart. Replace
`RELEASE_VERSION` below with the release you install, without the leading `v`,
and each `sha256:RELEASE_DIGEST` with the digest copied from that GitHub
Release; both are placeholders, not literal values.

```sh
docker pull ghcr.io/balcsida/graphnest/application@sha256:RELEASE_DIGEST
docker pull ghcr.io/balcsida/graphnest/node@sha256:RELEASE_DIGEST
helm pull oci://ghcr.io/balcsida/graphnest/charts/graphnest --version RELEASE_VERSION
```

Verify the copied artifacts with the commands included in the GitHub Release:

```sh
gh attestation verify "oci://ghcr.io/balcsida/graphnest/application@sha256:RELEASE_DIGEST" --repo "balcsida/graphnest"
gh attestation verify "oci://ghcr.io/balcsida/graphnest/node@sha256:RELEASE_DIGEST" --repo "balcsida/graphnest"
```

The pulled OCI chart already embeds both release image digests. The source-tree
chart remains generic, so its users must supply their own image repositories
and digests. `make helm-lint helm-test` verifies source chart structure;
`make image-test` builds and smoke-tests local images; `make helm-install-test`
installs the chart on a kind cluster and upgrades the latest release to it.

An operator must provide external PostgreSQL, digest-pinned application and
node images, and every existing Secret documented by the chart. The chart does
not create Secrets or PostgreSQL. Its migration failure blocks install or
upgrade and leaves the failed hook Job inspectable.

Keep the singleton Zoekt Service internal. The node's Zoekt and indexer
containers share a 250Gi `ReadWriteOnce` PVC only for Zoekt shards. Archive
extraction uses a bounded `emptyDir`. Select operator-managed
SSD-backed RWO storage with `node.storage.storageClassName`. Server and node
scheduling maps are independent, as are their resource settings; use them to
place the storage-heavy node separately from stateless server replicas.

The resource defaults in the chart README are measurement starting points, not
guarantees. Actual capacity must be based on measured source corpus size, index
size, indexing duration, and query concurrency rather than repository count
alone.
