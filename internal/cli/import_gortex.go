package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/balcsida/graphnest/internal/graphartifact"
	"github.com/balcsida/graphnest/internal/graphimport"
	"google.golang.org/protobuf/proto"
)

const importGortexUsage = "graphnest graph import gortex --export FILE [--prefix NAME] [--repo DIR] [--commit SHA] [--repository-id N] [--producer-version V] [--dry-run | --output FILE] [--expected-generation N] [--replace-producer] [--timeout D] [--format json|text]"

const gortexFreshDetail = "HEAD is the commit and no tracked file is modified or staged; file content was not compared, so the export must have been taken from this checkout with a fresh Gortex index"

func runImportGortex(ctx context.Context, args []string, env Environment, stdout, stderr io.Writer) error {
	flags := newFlags("import gortex", importGortexUsage, stderr)
	export := flags.String("export", "", "Gortex GraphML export `FILE` (- for standard input)")
	prefix := flags.String("prefix", "", "repo_prefix to import (default: the only one in the export)")
	dryRun := flags.Bool("dry-run", false, "convert and report without writing or publishing")
	output := flags.String("output", "", "write the artifact to `FILE` after verifying the checkout")
	repo := flags.String("repo", ".", "repository directory")
	repositoryID := flags.Int64("repository-id", 0, "GraphNest repository ID (required to write or publish)")
	expected := flags.Int64("expected-generation", 0, "when publishing, refuse unless the active published generation is `N` (0: none)")
	replaceProducer := flags.Bool("replace-producer", false, "when publishing, replace a generation published by another producer")
	commit := flags.String("commit", "", "commit SHA (default: git rev-parse HEAD in --repo)")
	producerVersion := flags.String("producer-version", "unknown", "Gortex version recorded as the producer version")
	timeout := flags.Duration("timeout", defaultTimeout, "time limit for reading, converting and publishing")
	format := addFormatFlag(flags)
	if err := parse(flags, args); err != nil {
		return err
	}
	if err := checkFormat(*format); err != nil {
		return err
	}
	if *export == "" {
		return usageError{"--export is required"}
	}
	if *dryRun && *output != "" {
		return usageError{"--dry-run and --output are mutually exclusive"}
	}
	publishing := !*dryRun && *output == ""
	if *timeout <= 0 {
		return usageError{"--timeout must be positive"}
	}
	idSet, expectedSet := false, false
	flags.Visit(func(f *flag.Flag) {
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
	if *export == "-" {
		exportPath = "<stdin>"
		if in == nil {
			in = strings.NewReader("")
		}
	} else {
		f, err := os.Open(*export)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}
	parsed, err := graphimport.ReadGortex(in)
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

	freshness := gortexFreshness(ctx, env, *repo, *commit, head, headErr, report.NotInCommit, artifact.Producer.Version)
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
func gortexFreshness(ctx context.Context, env Environment, repo, commit, head string, headErr error, notInCommit []string, producer string) graphimport.Freshness {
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
		f.Status, f.Detail = graphimport.StatusFresh, gortexFreshDetail
	}
	return f
}
