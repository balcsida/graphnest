package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/balcsida/graphnest/internal/graphartifact"
)

const gortexExport = "../graphimport/testdata/gortex.graphml"

// gortexEnv serves a two-file commit and a git whose HEAD is sha and whose status is status.
func gortexEnv(head, status string) Environment {
	env := testEnvWith(nil, fakeRepository{archive: tarOf(map[string][]byte{"a.go": []byte("package demo\n"), "b.go": []byte("package demo\n")})})
	env.Git = func(_ context.Context, dir string, args ...string) ([]byte, error) {
		switch args[0] {
		case "rev-parse":
			if len(args) > 1 && args[1] == "--show-toplevel" {
				return []byte(dir + "\n"), nil
			}
			return []byte(head + "\n"), nil
		case "--no-optional-locks":
			return []byte(status), nil
		}
		return nil, errors.New("unexpected git call")
	}
	return env
}

func gortexArgs(extra ...string) []string {
	return append([]string{"graph", "import", "gortex", "--export", gortexExport, "--prefix", "demo", "--repository-id", "42"}, extra...)
}

func TestGortexDryRunReport(t *testing.T) {
	code, stdout, stderr := run(t, gortexEnv(sha, ""), gortexArgs("--dry-run", "--commit", sha, "--producer-version", "0.64.12")...)
	if code != 0 || stderr != "" {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	report := decodeReport(t, stdout)
	if report.Command != "graph import gortex" || !report.DryRun || report.Published || report.Output != nil || report.Commit != sha || report.RepositoryID != 42 {
		t.Fatalf("%+v", report)
	}
	if report.Index.Producer.Name != "gortex" || report.Index.Producer.Version != "0.64.12" || report.Index.Producer.Configuration != "graphml" || report.Index.Path != gortexExport {
		t.Fatalf("%+v", report.Index)
	}
	if c := report.Counts; c.Nodes != 24 || c.Edges != 15 || c.Files != 2 || c.Unresolved != 2 || report.NodeKinds["file"] != 2 || report.EdgeKinds["calls"] != 5 {
		t.Fatalf("%+v %v %v", c, report.NodeKinds, report.EdgeKinds)
	}
	if f := report.Freshness; f.Status != "fresh" || len(f.NotInCommit) != 1 || f.NotInCommit[0] != "ghost.go" || !strings.Contains(f.Detail, "content was not compared") {
		t.Fatalf("%+v", f)
	}
	if len(report.Diagnostics.Dropped) == 0 || len(report.Artifact.ContentHash) != 64 || report.Artifact.Repository != "42" {
		t.Fatalf("%+v", report)
	}
}

func TestGortexDryRunWithoutRepositoryID(t *testing.T) {
	code, stdout, _ := run(t, gortexEnv(sha, ""), "graph", "import", "gortex", "--export", gortexExport, "--prefix", "demo", "--dry-run", "--format", "text")
	if code != 0 || !strings.Contains(stdout, "repository identity: unassigned") || !strings.Contains(stdout, "dropped facts:") || strings.Contains(stdout, "schema version") {
		t.Fatalf("code %d\n%s", code, stdout)
	}
}

func TestGortexOutputWritesArtifact(t *testing.T) {
	out := filepath.Join(t.TempDir(), "graph.pb")
	code, stdout, stderr := run(t, gortexEnv(sha, ""), gortexArgs("--output", out)...)
	if code != 0 || stderr != "" {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	report := decodeReport(t, stdout)
	if report.Output == nil || report.Output.Bytes != len(data) || report.Artifact.Bytes != len(data) {
		t.Fatalf("%+v", report)
	}
	artifact, err := graphartifact.ParseV2(data, graphartifact.Limits{})
	if err != nil || artifact.Producer.Name != "gortex" || artifact.Commit != sha || artifact.Repository != "42" || len(artifact.Nodes) != 24 || len(artifact.ContentHash) != 32 {
		t.Fatalf("%v %+v", err, artifact)
	}
}

func TestGortexStaleCheckoutIsRefused(t *testing.T) {
	other := strings.Repeat("b", 40)
	for name, env := range map[string]Environment{
		"other HEAD": gortexEnv(other, ""),
		"dirty":      gortexEnv(sha, " M a.go\n"),
	} {
		out := filepath.Join(t.TempDir(), "graph.pb")
		code, stdout, stderr := run(t, env, gortexArgs("--output", out, "--commit", sha)...)
		if code == 0 || !strings.Contains(stderr, "not fresh") {
			t.Errorf("%s: code %d stderr %q", name, code, stderr)
		}
		if report := decodeReport(t, stdout); report.Freshness.Status != "stale" || report.Output != nil || report.Published {
			t.Errorf("%s: %+v", name, report.Freshness)
		}
		if _, err := os.Stat(out); err == nil {
			t.Errorf("%s: artifact written", name)
		}
	}
	code, stdout, stderr := run(t, gortexEnv(sha, " M a.go\n"), gortexArgs("--dry-run")...)
	if code != 0 || stderr != "" {
		t.Errorf("dry run: code %d stderr %q", code, stderr)
	}
	if report := decodeReport(t, stdout); report.Freshness.Status != "stale" || len(report.Freshness.Modified) != 1 || report.Freshness.Modified[0] != "a.go" || report.Counts.Nodes != 24 {
		t.Errorf("dry run: %+v", report)
	}
}

func TestGortexSeveralPrefixesNeedPrefix(t *testing.T) {
	code, _, stderr := run(t, gortexEnv(sha, ""), "graph", "import", "gortex", "--export", gortexExport, "--dry-run")
	if code == 0 || !strings.Contains(stderr, "--prefix") || !strings.Contains(stderr, "demo, other") {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
}

func TestGortexExportFromStdin(t *testing.T) {
	data, err := os.ReadFile(gortexExport)
	if err != nil {
		t.Fatal(err)
	}
	env := gortexEnv(sha, "")
	env.Stdin = strings.NewReader(string(data))
	code, stdout, stderr := run(t, env, "graph", "import", "gortex", "--export", "-", "--prefix", "demo", "--dry-run")
	if code != 0 {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	if report := decodeReport(t, stdout); report.Counts.Nodes != 24 || report.Index.Path != "<stdin>" {
		t.Fatalf("%+v", report)
	}
}

func TestGortexRejectsBadInput(t *testing.T) {
	notGortex := filepath.Join(t.TempDir(), "x.graphml")
	if err := os.WriteFile(notGortex, []byte(`<graphml><key id="d0" for="node"/><graph/></graphml>`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"no export":      {"graph", "import", "gortex", "--dry-run"},
		"not gortex":     {"graph", "import", "gortex", "--export", notGortex, "--dry-run"},
		"missing file":   {"graph", "import", "gortex", "--export", "/nonexistent.graphml", "--dry-run"},
		"no repository":  {"graph", "import", "gortex", "--export", gortexExport, "--prefix", "demo", "--output", "x.pb"},
		"dry run output": {"graph", "import", "gortex", "--export", gortexExport, "--dry-run", "--output", "x.pb"},
	} {
		if code, _, stderr := run(t, gortexEnv(sha, ""), args...); code == 0 || stderr == "" {
			t.Errorf("%s: code %d stderr %q", name, code, stderr)
		}
	}
}

func TestGortexPublishRefusesArtifactOverServerLimit(t *testing.T) {
	s := newPublishServer(t, sha, activeSeven)
	s.status.Publication.MaxUploadBytes = 1000
	env := s.env(fakeRepository{archive: tarOf(map[string][]byte{"a.go": []byte("package demo\n"), "b.go": []byte("package demo\n")})})
	env.Git = gortexEnv(sha, "").Git
	code, _, stderr := run(t, env, gortexArgs("--commit", sha, "--replace-producer")...)
	if code != 1 || !strings.Contains(stderr, "bytes, but the server accepts at most 1000") || len(s.posts()) != 0 {
		t.Fatalf("code %d stderr %q posts %d", code, stderr, len(s.posts()))
	}
}
