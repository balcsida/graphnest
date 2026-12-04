# PostgreSQL graph generations

Migration 027 retains immutable graph generations in `graph_uploads`. Since
migrations 038 and 039, partial unique indexes permit one active v1 generation
per internal repository ID and two active v2 generations, one per source: the
v2 generations serve the entity, discovery, exploration and symbol workflows,
`context`, `impact` and `trace` read either version (see [Legacy queries over
v2](#legacy-queries-over-v2)), and no write retires a generation in another
slot. A SCIP upload publishes the SCIP-derived v2 generation, or the v1
generation when that one is dropped (see [Versions and
publication](#versions-and-publication)). Each publication locks the
repository, checks its indexed SHA, and writes all facts plus activation in
one transaction. Failure, cancellation, or a failed graph-job
completion rolls back retirement and all copied facts. A repository's older
SHA is not selected as current, but its existing generation remains readable
through its pinned upload ID until it is pruned (see [Retention of retired
generations](#retention-of-retired-generations)). Existing `graphquery.QuerySnapshot` triples need
no interface change.

## Versions and publication

V1 keeps its existing native node/edge tables and managed > SCIP precedence;
external wins over managed and SCIP. The legacy manifest and artifact readers
never advertise or decode v2. The old production upload, scanner and queue
APIs remain v1.

V2 has two independent slots, so two producers never compete. `POST /v1/graph/uploads` publishes an external
artifact (`source = external`, producer named by the artifact). A SCIP upload
derives a generation from the index (`source = scip`, producer `scip`,
`graphartifact.FromSCIPV2`): every non-local symbol is an entity at its
definition, each reference occurrence is a `references` edge from the innermost
definition whose `enclosing_range` contains it (or from the file entity when
the indexer recorded no enclosing range), package qualifiers become one
`imports` edge per file, and SCIP relationships become `implements`, `type_of`
and `references` edges. SCIP carries no file contents, so these generations
have no File facts.

The **published** slot (`source = external`) is read and replaced only by
`POST /v1/graph/uploads`; the **SCIP-derived** slot (`source = scip`) only by
SCIP uploads. A SCIP upload never reads, replaces or retires the published
slot, and never needs or triggers `replace_producer`. A publication's
`expected_generation` names the active published generation (0 when none), and
`replace_producer=true` is needed only when that generation's producer differs
from the artifact's; the SCIP-derived generation never counts as another
producer. Retry deduplication by content hash applies within the slot being
written. A derived graph that does not fit the limits in `Store.SCIPGraphLimits`
(`GRAPHNEST_SCIP_GENERATION_MAX_*`) retires only the SCIP-derived slot; the
reason, naming the limit, is stored in `scip_uploads.generation_dropped`.

Readiness picks, per repository and indexed commit, the published generation
when one is active at that commit, otherwise the SCIP-derived generation at
that commit, otherwise nothing (`graph_missing`). A publisher whose generation
goes stale therefore no longer blocks the SCIP-derived generation from
answering, and a publisher that catches up takes precedence again.

## Legacy queries over v2

`context`, `impact` and `trace` run the v1 engine (`graphquery.Service`) over
the three-method `graphquery.Store`. `Store.Manifests` picks one generation per
repository at its indexed commit: the published v2 generation, then a v1 graph
with source `managed` or `external`, then the SCIP-derived v2 generation, then
the SCIP-derived v1 graph. The pick travels as
`graphquery.QuerySnapshot.SchemaVersion`, and `Symbols` and `Neighbors` read
`graph_nodes`/`graph_edges` or `graph_v2_nodes`/`graph_v2_edges` accordingly.
Limits, ordering, boundaries and the snapshot check that reports
`generation_changed` stay in the engine and are the same for both.

Read through that store, a v2 entity is a symbol unless its kind is `file` or
`repository`. Its UID is `symbol:` plus the occurrence, its name, kind, path,
language, signature and range come from the stored fact, and it is a test
symbol by the same path rule as v1. The `calls`, `references`, `extends` and
`implements` relations read the edge kinds of the same name; in a SCIP-derived
generation `extends` also reads `type_of`, because the v1 SCIP graph reported
SCIP's `is_type_definition` relationships as `extends`. An edge without a
recorded confidence passes every `min_confidence` and reports 1. Frontier
lookups use `graph_v2_edges_outgoing` and `graph_v2_edges_incoming`.

A SCIP upload writes one of the two. When the derived v2 generation is stored,
the upload derives no v1 graph and retires the repository's active v1
generation if its source is `scip`. When the generation is dropped (too large,
invalid, or the repository is unavailable for publication), the upload derives
the v1 graph (`graphartifact.FromSCIP`) as before, and step 4 of the order
above answers. A v1 generation with source `managed` or `external` is never
retired by a SCIP upload. `RetireSupersededSCIPGraphs` does the same for v1
graphs stored by earlier releases, which derived both: it retires a SCIP-derived
v1 graph when the repository has an active SCIP-derived v2 generation at the
same commit or at the indexed commit. The migration 019 backfill skips those
repositories, so it cannot bring such a graph back.

`postgres.ReplaceGraphV2` is the storage entry point for external publication;
`ReplaceSCIP` publishes SCIP-derived generations through the same transactional
writer. It uses the generated v2 messages directly. Its trusted
`GraphPublication` context supplies the publisher, capability strings, expected
active upload ID, and explicit permission to switch producer/source. Expected
ID zero means no active generation. Every publication compares the expected
ID and exact indexed SHA under the repository lock. A different active
producer requires `AllowProviderChange`; changing a producer version or
configuration is still subject to the expected-generation check. An unavailable
repository is rejected. Authentication/authorization and capability claims
belong to the later publication service, not artifact-provided metadata.

For server storage, v2 `repository` is the canonical decimal string of the
public GitHub repository ID (`repositories.github_id`). It must match the
storage repository argument. It is never the internal PostgreSQL row ID. The
generic v2 wire/identity contract remains usable with other stable strings
outside server storage. Storage does not rewrite incoming repository identity,
producer evidence, or a supplied valid semantic hash. A missing hash is computed
on a validated clone; the caller's artifact is untouched.

The upload records schema version, publisher, capabilities, public repository,
producer name/version/configuration and semantic hash. V2 producer fields use
byte-preserving `producer_name`, `producer_version` and `producer_configuration`
columns; its unused legacy `analyzer_name`/`analyzer_version` fields are empty.
V1 keeps its existing analyzer text fields. Provider decisions compare the
original producer bytes, including embedded NUL. Existing v1 publisher identity
is unknown (`legacy`); existing capability lists are empty, not invented.

`graph_v2_nodes`, `graph_v2_edges`, `graph_v2_files`,
`graph_v2_unresolved`, and `graph_v2_diagnostics` contain upload-scoped facts.
Occurrences remain distinct even when declarations share names or edges share
endpoints. Composite foreign keys prohibit endpoints in another generation and
facts stored under the wrong artifact version. Kind and hash constraints apply
at the SQL boundary. Query columns cover kind/name/path, traversal endpoints,
confidence, visibility and exported status. Indexes cover both traversal
directions and node kind/name/path/visibility/exported predicates.

Each fact retains its full generated protobuf message; optional false, zero,
empty and missing values, partial or missing source coordinates, timestamps,
original source IDs, lists and extension JSON are preserved. The upload header
retains project metadata, diagnostics-independent import evidence and extensions.
Collection ordinals preserve wire ordering without relying on database row IDs.
`LoadGraphV2(repositoryID, uploadID)` reconstructs and validates the artifact in
a read-only repeatable-read transaction, including a retired generation that
has not been pruned yet, and accepts any size up to the hard maximums. The
caller must authorize the repository. V1 `LoadGraph` also uses repeatable-read
so concurrent deletion cannot return a header with missing nodes/edges.

## Bounded SQL keys and original string bytes

The wire contract permits 16 KiB identifiers and embedded U+0000 in many strings;
PostgreSQL B-tree entries are smaller and PostgreSQL `text` rejects NUL. V2
occurrences, endpoints, names, qualified names, language, visibility and paths
therefore store the original UTF-8 bytes as `bytea`. Optional absent values are
SQL NULL; present-empty values are zero-length bytea. The generated protobuf
payload remains complete and unchanged. Query code should scan these projections
into Go byte slices/strings, not cast arbitrary bytes back to PostgreSQL text.
Finite registry kinds and validated hexadecimal hashes remain bounded text.

Generated `occurrence_key`, `source_key`, `target_key` and file `path_key` columns
use PostgreSQL's built-in `sha256(bytea)` with no extension. Primary/foreign keys
and lookup indexes contain only these bounded 32-byte keys, upload IDs and
bounded registry/scalar values. Name/path/qualified-name/visibility indexes hash
the corresponding original bytea column. Unique identity digests reject a
collision atomically with the publication; they never merge or upsert facts.
Existing v1 qualified names and paths retain their original storage limits;
migration 027 adds no raw name/path B-tree indexes to v1 tables.

S1.04 queries must compare the original bytes along with hash equality. For
example, bind `$2` as the UTF-8 byte slice and use both conditions:

```sql
SELECT occurrence FROM graph_v2_nodes
WHERE upload_id=$1 AND sha256(name)=sha256($2::bytea) AND name=$2::bytea;
```

Endpoint joins likewise retain the exact-byte condition in addition to bounded
keys and upload scope:

```sql
SELECT target.payload
FROM graph_v2_edges edge
JOIN graph_v2_nodes target ON target.upload_id=edge.upload_id
  AND target.occurrence_key=edge.target_key AND target.occurrence=edge.target
WHERE edge.upload_id=$1 AND edge.source_key=sha256($2::bytea)
  AND edge.source=$2::bytea AND edge.kind=4;
```

Hash equality is only an index/join aid. It does not replace the original
identity/equality contract or change artifact limits. SQL NULL predicates remain
necessary when querying absent optional fields.

## Rollout and recovery

This is a **drained rollout**, not a mixed-binary rolling upgrade. Retained v1
generations alone make old binaries unsafe: their queries do not filter active
rows. Before migration, pause all graph/SCIP/index completion writers and drain
in-flight requests/jobs (with the Helm chart: scale the server and the node to
zero, see "Upgrades" in the operations guide). Apply migrations, deploy
compatible readers and writers
across the fleet, then resume writers. V2 generations are written in
production by every SCIP upload and by `POST /v1/graph/uploads`, so a
rollback to a binary without v2 readers is not supported once writers resume.
Migration 039 supersedes the index migration 038 created: it replaces the
single per-version index with one for v1 and one per source for v2, so the
drain applies to it as well. Migration 019's Go SCIP backfill now runs after all additive DDL within the same
migration transaction, so the current writer can safely handle historical data.

Failed publication leaves the previous active generation intact. A stale or
provider-conflicting publication must re-read state and obtain an explicit new
publication decision; do not blindly retry with a substituted generation ID.
There is no automatic old-generation activation, and a retired generation is
deleted an hour after it was retired. To recover
facts at the current indexed SHA, publish a validated artifact through the same
expected-generation checks. Rolling back to an old binary requires draining,
removing incompatible generations, and verifying its queries and writes against
the retained schema; it is not guaranteed merely by reverting a binary.

## Flow relationships and auxiliary nodes

Relationships flagged `Flow` in the registry (`arg_of`, `returns_to`,
`value_flow`) point from where a value comes from to where it goes. Queries that
read an edge as "source depends on target" filter them by passing the registry's
flow kinds as a `kind<>all(...)` parameter next to the existing `contains`
predicate; the `(upload_id, source_key|target_key, kind, ...)` indexes are
unchanged and plans keep using them. Nodes of the auxiliary kinds `local`,
`closure`, `type_parameter` and `builtin` get no `graph_v2_discovery` row. Symbol
search, entity selectors that give neither an occurrence, a name nor an auxiliary
kind (a path or a non-auxiliary kind alone), exported-symbol listings,
declaration counts, ambient classification and the top depended-on ranking skip
them. They remain in `graph_v2_nodes` and are returned by occurrence lookup, by
an exact-name or qualified-name entity selector, by an entity selector that names
an auxiliary kind, and as endpoints of neighbor listings.

Raw statistics do not skip them: the node count and the counts by kind in
`AggregateStats`, and the fan-in and fan-out degree counts, include auxiliary
nodes and flow edges.

## Retention of retired generations

A retired generation (`active = false`, `retired_at` set) is deleted by the
server an hour after it was retired. `PruneRetiredGraphGenerations` takes the
generation retired longest (`for update skip locked`, so replicas take
different ones) and deletes at most a batch of its facts in one transaction,
dependents first: `graph_edges`, `graph_nodes`, then `graph_v2_discovery`,
`graph_v2_edges`, `graph_v2_unresolved`, `graph_v2_diagnostics`,
`graph_v2_files` and `graph_v2_nodes`. The `graph_uploads` row is deleted in
the transaction that finds no facts left, so an interrupted prune resumes
where it stopped. The server's pass and its budget are described in the [operations
guide](operations.md#retired-generations-and-disk-space).

Readers of a retired generation, and why an hour is enough:

- A request that resolved the generation before its replacement committed
  reads it by pinned upload ID and then finds the active generation changed
  (`generation_changed`). Requests are bounded at seconds.
- A cursor carries a fingerprint over the upload IDs it started on. The next
  page compares it with the active generations and answers
  `generation_changed`; it never reads the retired rows.
- Explore session history is kept in memory per upload ID for 15 minutes and
  reads no generation.
- `expected_generation` is compared with the active generation and
  `replaced_generation` is only a number in the response.
- `RebuildGraphDiscovery` and `LoadGraphV2` take an explicit upload ID and
  answer `no rows` for a pruned one.

`retired_at` is the start of the transaction that replaced the generation,
and a large upload commits minutes after it started. The grace period has to
cover that, not only the request, which is why it is an hour and not a minute.

Deleting leaves the space allocated to the tables; see the operations guide
for `VACUUM FULL` and `pg_repack`. To delete every retired generation at once
during a maintenance window, with all graph readers and writers stopped:

```sql
BEGIN;
LOCK TABLE graph_uploads IN ACCESS EXCLUSIVE MODE;
SELECT count(*) AS retired_generations FROM graph_uploads WHERE NOT active;
DELETE FROM graph_uploads WHERE NOT active;
COMMIT;
```

Foreign keys cascade the deletion to the facts. This is one transaction of
whatever size the backlog has; the server's batches are the bounded way.

## Reproduce index-plan evidence

The opt-in `TestGraphV2IndexPlanEvidence` diagnostic creates an isolated test
schema, publishes 5,000 function nodes with unique names/paths and 5,000 calls
in a directed ring, runs `ANALYZE`, then checks the exact returned node/edge facts
before recording complete normal-planner `EXPLAIN (ANALYZE, BUFFERS, SETTINGS)`
output for name/path and both traversal directions. Each lookup combines a
bounded hash predicate with original-byte equality. It does not disable
sequential scans or assert optimizer plan names. The schema is dropped by the
existing test cleanup.

```sh
rtk proxy env GOTOOLCHAIN=go1.27.1 GOWORK=off \
  GRAPHNEST_GRAPH_INDEX_EVIDENCE=1 GRAPHNEST_REQUIRE_POSTGRES=1 \
  'GRAPHNEST_TEST_POSTGRES_DSN=postgres://graphnest:graphnest@127.0.0.1:32771/graphnest?sslmode=disable' \
  go test -tags=integration ./internal/postgres \
  -run '^TestGraphV2IndexPlanEvidence$' -count=1 -v
```

Use a test database DSN appropriate to the local environment. Without the
explicit `GRAPHNEST_GRAPH_INDEX_EVIDENCE=1` gate, the diagnostic is **skipped**;
that skip is not evidence of a successful index or performance check. The
retained [diagnostic source](../internal/postgres/graph_index_evidence_test.go)
and [observed PostgreSQL18.6 output](graph-storage-index-evidence.txt) make the
corpus, exact SQL, checked facts and full plans reviewable and repeatable.

This synthetic warm-cache check demonstrates useful generation-scoped indexes.
It does not establish production throughput, real-artifact disk growth,
large-repository or cold-cache latency, metadata selectivity, or online retention
performance. Plan choice and timings can change with PostgreSQL version, data
statistics and hardware; reruns should inspect their own full output.
