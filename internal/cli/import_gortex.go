package cli

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/balcsida/graphnest/internal/graphartifact"
	"github.com/balcsida/graphnest/internal/graphimport"
	"google.golang.org/protobuf/proto"
)

const importGortexUsage = "graphnest graph import gortex [--export FILE] [--prefix NAME] [--repo DIR] [--commit SHA] [--repository-id N] [--producer-version V] [--dry-run | --output FILE] [--expected-generation N] [--replace-producer] [--timeout D] [--format json|text]"

const gortexFreshDetail = "HEAD is the commit and no tracked file is modified or staged; file content was not compared, so the export must have been taken from this checkout with a fresh Gortex index"

const gortexRunFreshDetail = "HEAD is the commit and no tracked file is modified or staged; this command took the export from this checkout with --require-fresh; file content was not compared"

const gortexRunPrefixDetail = "HEAD is the commit and no tracked file is modified or staged; this command took the export for the gortex repository %s with --require-fresh, not matched to this checkout (a linked worktree's tracked repository may be on another commit); file content was not compared"

const gortexRunPath = "<gortex export>"

// countingReader counts the bytes read, to tell an empty export from a malformed one.
type countingReader struct {
	io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n += int64(n)
	return n, err
}

func runImportGortex(ctx context.Context, args []string, env Environment, stdout, stderr io.Writer) error {
	flags := newFlags("import gortex", importGortexUsage, stderr)
	export := flags.String("export", "", "read a Gortex GraphML export from `FILE` (- for standard input) instead of running gortex export on --repo")
	prefix := flags.String("prefix", "", "repo_prefix to import (default: the name gortex tracks the checkout under, or the only one in the export)")
	dryRun := flags.Bool("dry-run", false, "convert and report without writing or publishing")
	output := flags.String("output", "", "write the artifact to `FILE` after verifying the checkout")
	repo := flags.String("repo", ".", "repository directory")
	repositoryID := flags.Int64("repository-id", 0, "GraphNest repository ID (required to write or publish)")
	expected := flags.Int64("expected-generation", 0, "when publishing, refuse unless the active published generation is `N` (0: none)")
	replaceProducer := flags.Bool("replace-producer", false, "when publishing, replace a generation published by another producer")
	commit := flags.String("commit", "", "commit SHA (default: git rev-parse HEAD in --repo)")
	producerVersion := flags.String("producer-version", "unknown", "Gortex version recorded as the producer version (default: gortex version --short, else unknown)")
	timeout := flags.Duration("timeout", defaultTimeout, "time limit for exporting, reading, converting and publishing")
	format := addFormatFlag(flags)
	if err := parse(flags, args); err != nil {
		return err
	}
	*prefix = strings.TrimSpace(*prefix)
	if err := checkFormat(*format); err != nil {
		return err
	}
	if *dryRun && *output != "" {
		return usageError{"--dry-run and --output are mutually exclusive"}
	}
	publishing := !*dryRun && *output == ""
	if *timeout <= 0 {
		return usageError{"--timeout must be positive"}
	}
	idSet, expectedSet, versionSet := false, false, false
	flags.Visit(func(f *flag.Flag) {
		versionSet = versionSet || f.Name == "producer-version"
		idSet = idSet || f.Name == "repository-id"
		expectedSet = expectedSet || f.Name == "expected-generation"
	})
	if idSet && *repositoryID <= 0 {
		return usageError{"--repository-id must be a positive integer"}
	}
	if !*dryRun && !idSet {
		return usageError{"artifact output and publication need --repository-id, the identity the artifact is published under"}
	}
	if !publishing && (expectedSet || *replaceProducer) {
		return usageError{"--expected-generation and --replace-producer apply only when publishing"}
	}
	if expectedSet && *expected < 0 {
		return usageError{"--expected-generation must not be negative"}
	}
	if strings.TrimSpace(*producerVersion) == "" {
		return usageError{"--producer-version must not be empty"}
	}

	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	// git archive of a subdirectory would hold only that subtree, so every later step uses the checkout root.
	// A bare repository has no top level; an export file needs none, so there --repo stays as given.
	top, err := env.Git(ctx, *repo, "rev-parse", "--show-toplevel")
	root := strings.TrimSpace(string(top))
	if *export == "" {
		if err != nil {
			return fmt.Errorf("cannot find the git checkout of %s: %w", *repo, err)
		}
		if root == "" {
			return fmt.Errorf("cannot find the git checkout of %s", *repo)
		}
	}
	if err == nil && root != "" {
		*repo = root
	}
	headOut, headErr := env.Git(ctx, *repo, "rev-parse", "HEAD")
	head := strings.TrimSpace(string(headOut))
	if *commit == "" {
		if headErr != nil {
			return fmt.Errorf("cannot determine the commit with git rev-parse HEAD in %s (pass --commit): %w", *repo, headErr)
		}
		*commit = head
	}
	if !commitPattern.MatchString(*commit) {
		return errors.New("commit must be 40 lowercase hexadecimal characters")
	}

	in, exportPath := env.Stdin, *export
	var stream io.ReadCloser
	var counted *countingReader
	explicitPrefix := *prefix != ""
	switch {
	case *export == "":
		if stream, err = startGortexExport(ctx, env, *repo, *commit, head, headErr, !*dryRun, prefix, producerVersion, versionSet); err != nil {
			return err
		}
		counted = &countingReader{Reader: stream}
		in, exportPath = counted, gortexRunPath
	case *export == "-":
		exportPath = "<stdin>"
		if in == nil {
			in = strings.NewReader("")
		}
	default:
		f, err := os.Open(*export)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}
	parsed, err := graphimport.ReadGortex(in)
	if stream != nil {
		// A failed gortex leaves a truncated stream; its exit status says why, so it outranks the parse error.
		io.Copy(io.Discard, stream)
		if closeErr := stream.Close(); closeErr != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("gortex export did not finish within --timeout %s", *timeout)
			}
			msg := firstLine(closeErr.Error())
			var exit *exec.ExitError
			if errors.As(closeErr, &exit) && exit.ExitCode() == 4 {
				msg += ": the graph did not catch up with the working tree"
			}
			return fmt.Errorf("gortex export failed: %s", msg)
		}
		if err != nil && counted.n == 0 {
			return errors.New("gortex printed no export")
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", exportPath, err)
	}
	identity := "unassigned"
	if idSet {
		identity = strconv.FormatInt(*repositoryID, 10)
	}
	artifact, report, err := graphimport.ConvertGortex(ctx, env.Repository, *repo, parsed, graphimport.GortexOptions{
		Repository: identity, Commit: *commit, Prefix: *prefix, ProducerVersion: *producerVersion,
	})
	if err != nil {
		return err
	}
	// SemanticHashV2 validates the artifact; the hash is the only change after that, so marshal without validating again.
	hash, err := graphartifact.SemanticHashV2(artifact, graphartifact.Limits{})
	if err != nil {
		return fmt.Errorf("converted artifact is invalid: %w", err)
	}
	artifact.ContentHash = hash
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(artifact)
	if err != nil {
		return err
	}

	freshDetail := gortexFreshDetail
	switch {
	case stream != nil && explicitPrefix:
		freshDetail = fmt.Sprintf(gortexRunPrefixDetail, *prefix)
	case stream != nil:
		freshDetail = gortexRunFreshDetail
	}
	freshness := gortexFreshness(ctx, env, *repo, *commit, head, headErr, report.NotInCommit, artifact.Producer.Version, freshDetail)
	var refusal error
	if freshness.Status != graphimport.StatusFresh && !*dryRun {
		refusal = fmt.Errorf("the checkout is not fresh (status=%s): %s", freshness.Status, freshness.Detail)
	}
	var written *outputReport
	if *output != "" && refusal == nil {
		if err := os.WriteFile(*output, encoded, 0o644); err != nil {
			return err
		}
		written = &outputReport{Path: *output, Bytes: len(encoded)}
	}
	var server *serverReport
	var publication *publicationReport
	if publishing && refusal == nil {
		request := publishRequest{RepositoryID: *repositoryID, Commit: *commit, Producer: artifact.Producer.Name, Data: encoded, ReplaceProducer: *replaceProducer, Timeout: *timeout}
		if expectedSet {
			request.ExpectedGeneration = expected
		}
		if server, publication, err = publishArtifact(ctx, env, stderr, request); err != nil {
			return err
		}
	}
	dropped := []string{}
	for _, reason := range slices.Sorted(maps.Keys(report.Dropped)) {
		dropped = append(dropped, fmt.Sprintf("%s: %d", reason, report.Dropped[reason]))
	}
	result := importReport{
		Command: "graph import gortex",
		DryRun:  *dryRun,
		Index: indexReport{Path: exportPath, Producer: producerReport{
			Name: artifact.Producer.Name, Version: artifact.Producer.Version, Configuration: artifact.Producer.Configuration,
		}},
		RepositoryID: *repositoryID,
		Commit:       *commit,
		Freshness:    freshness,
		Counts:       countsReport{Nodes: report.Nodes, Edges: report.Edges, Files: report.Files, Unresolved: report.Unresolved},
		NodeKinds:    report.NodeKinds,
		EdgeKinds:    report.EdgeKinds,
		Artifact:     artifactReport{Repository: identity, Bytes: len(encoded), ContentHash: hex.EncodeToString(hash)},
		Diagnostics:  diagnostics{UnresolvedReferences: report.Unresolved, Dropped: dropped},
		Output:       written,
		Server:       server,
		Publication:  publication,
		Published:    publication != nil,
	}
	var writeErr error
	if *format == "text" {
		_, writeErr = io.WriteString(stdout, formatImportReport(result, refusal))
	} else {
		writeErr = writeJSON(stdout, result)
	}
	if writeErr != nil {
		return writeErr
	}
	return refusal
}

// gortexFreshness checks only what git can say: HEAD is the commit and no tracked file differs from it.
func gortexFreshness(ctx context.Context, env Environment, repo, commit, head string, headErr error, notInCommit []string, producer, freshDetail string) graphimport.Freshness {
	f := graphimport.Freshness{Commit: commit, Producer: "gortex " + producer, Modified: []string{}, NotInCommit: notInCommit, NotIndexed: []string{}, Unverified: []string{}}
	status, err := env.Git(ctx, repo, "--no-optional-locks", "status", "--porcelain", "--untracked-files=no")
	switch {
	case headErr != nil || err != nil:
		f.Status, f.Detail = graphimport.StatusUnverifiable, fmt.Sprintf("cannot read the state of %s with git: %v", repo, errors.Join(headErr, err))
	case head != commit:
		f.Status, f.Detail = graphimport.StatusStale, fmt.Sprintf("HEAD of %s is %s, not %s; check out the commit and take a new export", repo, head, commit)
	case strings.TrimSpace(string(status)) != "":
		for _, line := range strings.Split(strings.TrimRight(string(status), "\n"), "\n") {
			f.Modified = append(f.Modified, strings.TrimSpace(line[min(3, len(line)):]))
		}
		f.Status, f.Detail = graphimport.StatusStale, "tracked files are modified or staged; use a clean checkout of the commit and take a new export"
	default:
		f.Status, f.Detail = graphimport.StatusFresh, freshDetail
	}
	return f
}

// startGortexExport resolves the prefix and producer version, then starts gortex export of the checkout at repo.
// It refuses a checkout already known to be stale before the slow export when the import would write or publish.
func startGortexExport(ctx context.Context, env Environment, repo string, commit, head string, headErr error, writing bool, prefix, producerVersion *string, versionSet bool) (io.ReadCloser, error) {
	if env.Gortex == nil {
		return nil, errors.New("gortex cannot run in this environment; use --export FILE")
	}
	if f := gortexFreshness(ctx, env, repo, commit, head, headErr, nil, "", ""); writing && f.Status != graphimport.StatusFresh {
		return nil, fmt.Errorf("the checkout is not fresh (status=%s): %s", f.Status, f.Detail)
	}
	var err error
	if *prefix == "" {
		if *prefix, err = gortexPrefix(ctx, env, repo); err != nil {
			return nil, err
		}
	}
	if !versionSet {
		if out, err := gortexOutput(ctx, env, repo, "version", "--short"); err == nil && strings.TrimSpace(string(out)) != "" {
			*producerVersion = strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
		}
	}
	stream, err := env.Gortex(ctx, repo, "export", repo, "--format", "graphml", "--repo", *prefix, "--no-progress", "--require-fresh")
	if err != nil {
		return nil, gortexStartError(err)
	}
	return stream, nil
}

func gortexStartError(err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return errors.New("gortex is not installed or not on PATH; --export FILE reads an existing export instead")
	}
	return fmt.Errorf("cannot run gortex: %w", err)
}

// gortexOutput runs a short gortex command and returns its output.
func gortexOutput(ctx context.Context, env Environment, dir string, args ...string) ([]byte, error) {
	stream, err := env.Gortex(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	out, readErr := io.ReadAll(io.LimitReader(stream, 1<<20))
	io.Copy(io.Discard, stream)
	return out, errors.Join(readErr, stream.Close())
}

// gortexPrefix returns the name gortex tracks the checkout at root under.
func gortexPrefix(ctx context.Context, env Environment, root string) (string, error) {
	out, err := gortexOutput(ctx, env, root, "repos", "--json")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", gortexStartError(err)
		}
		return "", fmt.Errorf("gortex repos failed: %s", firstLine(err.Error()))
	}
	var repos []struct{ Name, Path string }
	if err := json.Unmarshal(out, &repos); err != nil {
		return "", fmt.Errorf("cannot read gortex repos --json: %w", err)
	}
	for _, r := range repos {
		if r.Name != "" && strings.TrimSpace(r.Path) != "" && samePath(r.Path, root) {
			return r.Name, nil
		}
	}
	return "", fmt.Errorf("gortex does not track %s; track it with `gortex track %s`, or for a linked worktree of a tracked repository pass --prefix NAME", root, root)
}

// samePath compares by file identity when both paths exist, else by the cleaned strings.
func samePath(a, b string) bool {
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(ia, ib)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return "no error output"
}
