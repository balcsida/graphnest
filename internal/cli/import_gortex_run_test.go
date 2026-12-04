package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/balcsida/graphnest/internal/graphimport"
)

type fakeStream struct {
	io.Reader
	closeErr error
}

func (s fakeStream) Close() error { return s.closeErr }

// fakeGortex answers version, repos --json and export like the gortex CLI and records every call.
type fakeGortex struct {
	t          *testing.T
	repos      string
	versionErr error
	versionOut string // default: one line
	reposErr   error  // returned by Close of the repos stream
	noExport   bool   // export prints nothing and succeeds
	exportBody string // default: the testdata export
	exportErr  error  // returned by Close of the export stream
	startErr   error
	calls      [][]string
	dir        string // the directory gortex must run in
}

func (g *fakeGortex) run(_ context.Context, dir string, args ...string) (io.ReadCloser, error) {
	if dir != g.dir {
		g.t.Errorf("gortex ran in %q, want %q", dir, g.dir)
	}
	g.calls = append(g.calls, args)
	if g.startErr != nil {
		return nil, g.startErr
	}
	switch args[0] {
	case "version":
		out := g.versionOut
		if out == "" {
			out = "v0.64.12+824fbf7\n"
		}
		return fakeStream{strings.NewReader(out), g.versionErr}, nil
	case "repos":
		return fakeStream{strings.NewReader(g.repos), g.reposErr}, nil
	case "export":
		body := g.exportBody
		if body == "" && !g.noExport {
			data, err := os.ReadFile(gortexExport)
			if err != nil {
				g.t.Fatal(err)
			}
			body = string(data)
		}
		return fakeStream{strings.NewReader(body), g.exportErr}, nil
	}
	return nil, errors.New("unexpected gortex call")
}

func (g *fakeGortex) call(name string) []string {
	for _, c := range g.calls {
		if c[0] == name {
			return c
		}
	}
	return nil
}

// runEnv is gortexEnv whose git reports toplevel as the checkout root.
func runEnv(g *fakeGortex, head, status, toplevel string) Environment {
	env := gortexEnv(head, status)
	inner := env.Git
	env.Git = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		if args[0] == "rev-parse" && len(args) > 1 && args[1] == "--show-toplevel" {
			return []byte(toplevel + "\n"), nil
		}
		return inner(ctx, dir, args...)
	}
	g.dir = toplevel
	env.Gortex = g.run
	return env
}

func runArgs(root string, extra ...string) []string {
	return append([]string{"graph", "import", "gortex", "--repo", root, "--repository-id", "42", "--dry-run", "--commit", sha}, extra...)
}

func reposJSON(path string) string {
	return `[{"name":"other","path":"/elsewhere/other"},{"name":"demo","path":"` + path + `","stale":true}]`
}

func TestGortexRunTakesTheExport(t *testing.T) {
	root := t.TempDir()
	g := &fakeGortex{t: t, repos: reposJSON(root)}
	code, stdout, stderr := run(t, runEnv(g, sha, "", root), runArgs(root)...)
	if code != 0 || stderr != "" {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	want := []string{"export", root, "--format", "graphml", "--repo", "demo", "--no-progress", "--require-fresh"}
	if got := g.call("export"); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("export args %q, want %q", got, want)
	}
	report := decodeReport(t, stdout)
	if report.Index.Path != "<gortex export>" || report.Index.Producer.Version != "v0.64.12+824fbf7" || report.Counts.Nodes != 24 {
		t.Fatalf("%+v", report.Index)
	}
	if d := report.Freshness.Detail; report.Freshness.Status != "fresh" || !strings.Contains(d, "took the export from this checkout with --require-fresh") || !strings.Contains(d, "content was not compared") {
		t.Fatalf("%+v", report.Freshness)
	}
}

func TestGortexRunMatchesSymlinkedRoot(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	g := &fakeGortex{t: t, repos: reposJSON(root)}
	if code, _, stderr := run(t, runEnv(g, sha, "", link), runArgs(link)...); code != 0 {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	if got := g.call("export"); got == nil || got[1] != link || got[5] != "demo" {
		t.Fatalf("%q", got)
	}
}

func TestGortexRunPrefixSkipsLookup(t *testing.T) {
	root := t.TempDir()
	g := &fakeGortex{t: t, repos: "not json"}
	if code, _, stderr := run(t, runEnv(g, sha, "", root), runArgs(root, "--prefix", "demo")...); code != 0 {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	if g.call("repos") != nil || g.call("export")[5] != "demo" {
		t.Fatalf("%q", g.calls)
	}
}

func TestGortexRunUntrackedDirectory(t *testing.T) {
	root := t.TempDir()
	g := &fakeGortex{t: t, repos: `[{"name":"secretproject","path":"/elsewhere/secret"}]`}
	code, _, stderr := run(t, runEnv(g, sha, "", root), runArgs(root)...)
	if code == 0 || !strings.Contains(stderr, root) || !strings.Contains(stderr, "gortex track "+root) || !strings.Contains(stderr, "linked worktree") || !strings.Contains(stderr, "--prefix NAME") {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	if strings.Contains(stderr, "secretproject") || strings.Contains(stderr, "/elsewhere") || g.call("export") != nil {
		t.Fatalf("stderr %q calls %q", stderr, g.calls)
	}
}

func TestGortexRunProducerVersion(t *testing.T) {
	root := t.TempDir()
	for name, tc := range map[string]struct {
		g     *fakeGortex
		extra []string
		want  string
	}{
		"from gortex":    {&fakeGortex{t: t, repos: reposJSON(root)}, nil, "v0.64.12+824fbf7"},
		"explicit wins":  {&fakeGortex{t: t, repos: reposJSON(root)}, []string{"--producer-version", "9.9"}, "9.9"},
		"version failed": {&fakeGortex{t: t, repos: reposJSON(root), versionErr: errors.New("boom")}, nil, "unknown"},
	} {
		code, stdout, stderr := run(t, runEnv(tc.g, sha, "", root), runArgs(root, tc.extra...)...)
		if code != 0 {
			t.Fatalf("%s: code %d stderr %q", name, code, stderr)
		}
		if got := decodeReport(t, stdout).Index.Producer.Version; got != tc.want {
			t.Errorf("%s: version %q, want %q", name, got, tc.want)
		}
	}
}

func TestGortexRunExportFailure(t *testing.T) {
	root := t.TempDir()
	data, err := os.ReadFile(gortexExport)
	if err != nil {
		t.Fatal(err)
	}
	g := &fakeGortex{t: t, repos: reposJSON(root), exportBody: string(data[:len(data)/2]), exportErr: errors.New("\nError: the gortex daemon is gone\nUsage: gortex export")}
	code, _, stderr := run(t, runEnv(g, sha, "", root), runArgs(root)...)
	if code != 1 || !strings.Contains(stderr, "gortex export failed: Error: the gortex daemon is gone") || strings.Contains(stderr, "Usage") || strings.Contains(stderr, "XML") {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
}

func TestGortexRunMissingGortex(t *testing.T) {
	root := t.TempDir()
	g := &fakeGortex{t: t, startErr: &exec.Error{Name: "gortex", Err: exec.ErrNotFound}}
	code, _, stderr := run(t, runEnv(g, sha, "", root), runArgs(root, "--prefix", "demo")...)
	if code != 1 || !strings.Contains(stderr, "gortex is not installed or not on PATH") || !strings.Contains(stderr, "--export FILE") {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
}

func TestGortexExportFileNeverRunsGortex(t *testing.T) {
	g := &fakeGortex{t: t}
	env := gortexEnv(sha, "")
	env.Gortex = g.run
	if code, _, stderr := run(t, env, gortexArgs("--dry-run")...); code != 0 {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	if len(g.calls) != 0 {
		t.Fatalf("%q", g.calls)
	}
}

func TestGortexRunRefusesStaleCheckoutBeforeExport(t *testing.T) {
	root := t.TempDir()
	for name, env := range map[string]func(*fakeGortex) Environment{
		"other HEAD": func(g *fakeGortex) Environment { return runEnv(g, strings.Repeat("b", 40), "", root) },
		"dirty":      func(g *fakeGortex) Environment { return runEnv(g, sha, " M a.go\n", root) },
	} {
		g := &fakeGortex{t: t, repos: reposJSON(root)}
		args := []string{"graph", "import", "gortex", "--repo", root, "--repository-id", "42", "--commit", sha, "--output", filepath.Join(t.TempDir(), "g.pb")}
		code, _, stderr := run(t, env(g), args...)
		if code != 1 || !strings.Contains(stderr, "not fresh") || len(g.calls) != 0 {
			t.Errorf("%s: code %d stderr %q calls %q", name, code, stderr, g.calls)
		}
	}
}

func exitError(t *testing.T, mode string) error {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestGortexHelperProcess$")
	cmd.Env = append(os.Environ(), "GN_HELPER_MODE="+mode)
	err := cmd.Run()
	if err == nil {
		t.Fatal("helper exited 0")
	}
	return err
}

// recordingEnv reports every directory git and the repository ran in.
func recordingEnv(env Environment) (Environment, *[]string) {
	dirs := &[]string{}
	inner := env.Git
	env.Git = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		*dirs = append(*dirs, dir)
		return inner(ctx, dir, args...)
	}
	env.Repository = dirRepo{env.Repository, dirs}
	return env, dirs
}

type dirRepo struct {
	graphimport.Git
	dirs *[]string
}

func (r dirRepo) Archive(ctx context.Context, dir, commit string) (io.ReadCloser, error) {
	*r.dirs = append(*r.dirs, dir)
	return r.Git.Archive(ctx, dir, commit)
}

func TestGortexRunUsesCheckoutRoot(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "internal", "cli")
	g := &fakeGortex{t: t, repos: reposJSON(root)}
	env, dirs := recordingEnv(runEnv(g, sha, "", root))
	if code, _, stderr := run(t, env, runArgs(sub)...); code != 0 {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	for i, d := range *dirs {
		if (i == 0) != (d == sub) {
			t.Fatalf("directories %q: only the first call may use %s", *dirs, sub)
		}
	}
}

func TestGortexExportFileUsesCheckoutRoot(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "internal")
	base := gortexEnv(sha, "")
	base.Git = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		if args[0] == "rev-parse" && len(args) > 1 && args[1] == "--show-toplevel" {
			return []byte(root + "\n"), nil
		}
		return gortexEnv(sha, "").Git(ctx, dir, args...)
	}
	env, dirs := recordingEnv(base)
	if code, _, stderr := run(t, env, gortexArgs("--dry-run", "--repo", sub)...); code != 0 {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	for i, d := range *dirs {
		if (i == 0) != (d == sub) {
			t.Fatalf("directories %q: only the first call may use %s", *dirs, sub)
		}
	}
}

func TestGortexCheckoutNotFound(t *testing.T) {
	root := t.TempDir()
	for name, git := range map[string]func() ([]byte, error){
		"git fails": func() ([]byte, error) { return nil, errors.New("not a git repository") },
		"no output": func() ([]byte, error) { return []byte("\n"), nil },
	} {
		g := &fakeGortex{t: t, repos: reposJSON(root)}
		env := runEnv(g, sha, "", root)
		inner := env.Git
		env.Git = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
			if args[0] == "rev-parse" && len(args) > 1 && args[1] == "--show-toplevel" {
				return git()
			}
			return inner(ctx, dir, args...)
		}
		code, _, stderr := run(t, env, runArgs(root, "--prefix", "demo")...)
		if code != 1 || !strings.Contains(stderr, "cannot find the git checkout") || strings.Contains(stderr, "%!") || len(g.calls) != 0 {
			t.Errorf("%s: code %d stderr %q calls %q", name, code, stderr, g.calls)
		}
	}
}

// A bare repository has no top level, yet rev-parse HEAD and git archive work there.
func TestGortexExportFileKeepsRepoWithoutCheckout(t *testing.T) {
	bare := t.TempDir()
	for name, git := range map[string]func() ([]byte, error){
		"git fails": func() ([]byte, error) { return nil, errors.New("this operation must be run in a work tree") },
		"no output": func() ([]byte, error) { return []byte("\n"), nil },
	} {
		base := gortexEnv(sha, "")
		inner := base.Git
		base.Git = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
			if args[0] == "rev-parse" && len(args) > 1 && args[1] == "--show-toplevel" {
				return git()
			}
			return inner(ctx, dir, args...)
		}
		env, dirs := recordingEnv(base)
		if code, _, stderr := run(t, env, gortexArgs("--dry-run", "--commit", sha, "--repo", bare)...); code != 0 || stderr != "" {
			t.Fatalf("%s: code %d stderr %q", name, code, stderr)
		}
		archived := false
		for _, d := range *dirs {
			archived = archived || d == bare
			if d != bare {
				t.Fatalf("%s: directories %q: only %s may be used", name, *dirs, bare)
			}
		}
		if !archived {
			t.Fatalf("%s: nothing ran in %s", name, bare)
		}
	}
}

func TestGortexRunTimeout(t *testing.T) {
	root := t.TempDir()
	g := &fakeGortex{t: t, repos: reposJSON(root), exportErr: errors.New("signal: killed")}
	code, _, stderr := run(t, runEnv(g, sha, "", root), runArgs(root, "--timeout", "1ns")...)
	if code != 1 || !strings.Contains(stderr, "gortex export did not finish within --timeout 1ns") || strings.Contains(stderr, "killed") {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
}

func TestGortexPrefixLookup(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	upper := strings.ToUpper(root)
	_, upperErr := os.Stat(upper)
	for name, tc := range map[string]struct {
		root, repos string
		skip        bool
		want        string
	}{
		"empty path never matches":  {cwd, `[{"name":"x","path":""},{"name":"y","path":"  "}]`, false, ""},
		"path in another case":      {root, reposJSON(upper), upperErr != nil, "demo"},
		"missing path, same string": {"/nonexistent/checkout", reposJSON("/nonexistent/checkout/"), false, "demo"},
		"missing path, other path":  {"/nonexistent/checkout", reposJSON("/nonexistent/other"), false, ""},
	} {
		if tc.skip {
			continue
		}
		g := &fakeGortex{t: t, repos: tc.repos}
		code, _, stderr := run(t, runEnv(g, sha, "", tc.root), runArgs(tc.root)...)
		if got := g.call("export"); tc.want == "" && (got != nil || code == 0) || tc.want != "" && (got == nil || got[5] != tc.want) {
			t.Errorf("%s: code %d stderr %q calls %q", name, code, stderr, g.calls)
		}
	}
}

func TestGortexRunPrefixDetail(t *testing.T) {
	root := t.TempDir()
	g := &fakeGortex{t: t, repos: "not json"}
	_, stdout, _ := run(t, runEnv(g, sha, "", root), runArgs(root, "--prefix", "demo")...)
	f := decodeReport(t, stdout).Freshness
	d := f.Detail
	if f.Status != "fresh" || !strings.Contains(d, "gortex repository demo") || !strings.Contains(d, "--require-fresh") || !strings.Contains(d, "not matched to this checkout") || !strings.Contains(d, "content was not compared") || strings.Contains(d, "from this checkout") {
		t.Fatalf("%+v", f)
	}
}

func TestGortexRunFailureMessages(t *testing.T) {
	root := t.TempDir()
	for name, tc := range map[string]struct {
		g    *fakeGortex
		want string
	}{
		"no stderr":      {&fakeGortex{t: t, exportErr: exitError(t, "exit3")}, "gortex export failed: exit status 3"},
		"exit 4":         {&fakeGortex{t: t, exportErr: exitError(t, "exit4")}, "exit status 4: the graph did not catch up with the working tree"},
		"no export":      {&fakeGortex{t: t, noExport: true}, "gortex printed no export"},
		"complete+close": {&fakeGortex{t: t, exportErr: errors.New("Error: late failure")}, "gortex export failed: Error: late failure"},
	} {
		tc.g.repos = reposJSON(root)
		code, _, stderr := run(t, runEnv(tc.g, sha, "", root), runArgs(root)...)
		if code != 1 || !strings.Contains(stderr, tc.want) || strings.Contains(stderr, "not a Gortex export") {
			t.Errorf("%s: code %d stderr %q", name, code, stderr)
		}
	}
}

func TestGortexRunReposFailures(t *testing.T) {
	root := t.TempDir()
	for name, tc := range map[string]struct {
		g    *fakeGortex
		want string
	}{
		"gortex missing": {&fakeGortex{t: t, startErr: &exec.Error{Name: "gortex", Err: exec.ErrNotFound}}, "gortex is not installed or not on PATH"},
		"repos fails":    {&fakeGortex{t: t, reposErr: errors.New("Error: daemon down\nUsage: x")}, "gortex repos failed: Error: daemon down"},
		"invalid JSON":   {&fakeGortex{t: t, repos: "<html>"}, "cannot read gortex repos --json"},
	} {
		code, _, stderr := run(t, runEnv(tc.g, sha, "", root), runArgs(root)...)
		if code != 1 || !strings.Contains(stderr, tc.want) || strings.Contains(stderr, "Usage") || tc.g.call("export") != nil {
			t.Errorf("%s: code %d stderr %q", name, code, stderr)
		}
	}
}

func TestGortexRunProducerVersionDetails(t *testing.T) {
	root := t.TempDir()
	for name, tc := range map[string]struct {
		g     *fakeGortex
		extra []string
		want  string
	}{
		"explicit unknown": {&fakeGortex{t: t}, []string{"--producer-version", "unknown"}, "unknown"},
		"first line only":  {&fakeGortex{t: t, versionOut: "\nv1.2.3\nupdate available\n"}, nil, "v1.2.3"},
	} {
		tc.g.repos = reposJSON(root)
		code, stdout, stderr := run(t, runEnv(tc.g, sha, "", root), runArgs(root, tc.extra...)...)
		if code != 0 {
			t.Fatalf("%s: code %d stderr %q", name, code, stderr)
		}
		if got := decodeReport(t, stdout).Index.Producer.Version; got != tc.want {
			t.Errorf("%s: version %q, want %q", name, got, tc.want)
		}
	}
}

func TestGortexRunWhitespacePrefix(t *testing.T) {
	root := t.TempDir()
	g := &fakeGortex{t: t, repos: reposJSON(root)}
	if code, _, stderr := run(t, runEnv(g, sha, "", root), runArgs(root, "--prefix", "  ")...); code != 0 {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	if g.call("repos") == nil || g.call("export")[5] != "demo" {
		t.Fatalf("%q", g.calls)
	}
}

func TestGortexRunDryRunOnStaleCheckout(t *testing.T) {
	root := t.TempDir()
	g := &fakeGortex{t: t, repos: reposJSON(root)}
	code, stdout, stderr := run(t, runEnv(g, strings.Repeat("b", 40), "", root), runArgs(root)...)
	if code != 0 || g.call("export") == nil || decodeReport(t, stdout).Freshness.Status != "stale" {
		t.Fatalf("code %d stderr %q calls %q", code, stderr, g.calls)
	}
}

func TestGortexExportStdinNeverRunsGortex(t *testing.T) {
	data, err := os.ReadFile(gortexExport)
	if err != nil {
		t.Fatal(err)
	}
	g := &fakeGortex{t: t}
	env := gortexEnv(sha, "")
	env.Gortex = g.run
	env.Stdin = strings.NewReader(string(data))
	if code, _, stderr := run(t, env, "graph", "import", "gortex", "--export", "-", "--prefix", "demo", "--dry-run"); code != 0 || len(g.calls) != 0 {
		t.Fatalf("code %d stderr %q calls %q", code, stderr, g.calls)
	}
}

func TestGortexRunTextFormat(t *testing.T) {
	root := t.TempDir()
	g := &fakeGortex{t: t, repos: reposJSON(root)}
	code, stdout, stderr := run(t, runEnv(g, sha, "", root), runArgs(root, "--format", "text")...)
	if code != 0 || !strings.Contains(stdout, "<gortex export>") || !strings.Contains(stdout, "took the export from this checkout") {
		t.Fatalf("code %d stderr %q\n%s", code, stderr, stdout)
	}
}

// TestGortexHelperProcess is the gortex stand-in that startGortex runs through the test binary.
func TestGortexHelperProcess(t *testing.T) {
	switch os.Getenv("GN_HELPER_MODE") {
	case "":
		return
	case "stream":
		os.Stdout.WriteString("line one\nline two\n")
	case "fail":
		os.Stderr.WriteString("Error: it broke\n")
		os.Exit(3)
	case "noisy":
		os.Stderr.WriteString(strings.Repeat("x", 100000))
		os.Exit(1)
	case "exit3":
		os.Exit(3)
	case "exit4":
		os.Exit(4)
	case "grandchild":
		cmd := exec.Command(os.Args[0], "-test.run=^TestGortexHelperProcess$")
		cmd.Env = append(os.Environ(), "GN_HELPER_MODE=sleep")
		cmd.Stdout = os.Stdout
		if err := cmd.Start(); err != nil {
			os.Exit(9)
		}
		time.Sleep(time.Minute)
	case "sleep":
		time.Sleep(4 * time.Second)
	}
	os.Exit(0)
}

func useHelper(t *testing.T, mode string) {
	t.Helper()
	old := gortexBinary
	gortexBinary = os.Args[0]
	t.Cleanup(func() { gortexBinary = old })
	t.Setenv("GN_HELPER_MODE", mode)
}

func startHelper(ctx context.Context, t *testing.T) io.ReadCloser {
	t.Helper()
	stream, err := startGortex(ctx, t.TempDir(), "-test.run=^TestGortexHelperProcess$")
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

func TestStartGortexStreamsOutput(t *testing.T) {
	useHelper(t, "stream")
	stream := startHelper(context.Background(), t)
	out, err := io.ReadAll(stream)
	if err != nil || string(out) != "line one\nline two\n" {
		t.Fatalf("%q %v", out, err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStartGortexFailureCarriesStandardError(t *testing.T) {
	useHelper(t, "fail")
	stream := startHelper(context.Background(), t)
	io.Copy(io.Discard, stream)
	err := stream.Close()
	if err == nil || !strings.Contains(err.Error(), "Error: it broke") {
		t.Fatalf("%v", err)
	}
	// The exit status must survive next to the text: the exit-4 hint is chosen from it.
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 || firstLine(err.Error()) != "Error: it broke" {
		t.Fatalf("exit status or first line lost: %v", err)
	}
}

func TestStartGortexBoundsStandardError(t *testing.T) {
	useHelper(t, "noisy")
	stream := startHelper(context.Background(), t)
	io.Copy(io.Discard, stream)
	if err := stream.Close(); err == nil || err.Error() != strings.Repeat("x", 4096)+"\nexit status 1" {
		t.Fatalf("want 4096 bytes of standard error and the exit status, got %.60v", err)
	}
}

func TestStartGortexMissingBinary(t *testing.T) {
	old := gortexBinary
	gortexBinary = "graphnest-no-such-gortex"
	t.Cleanup(func() { gortexBinary = old })
	if _, err := startGortex(context.Background(), t.TempDir(), "version"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("%v", err)
	}
}

func TestStartGortexDeadlineBeatsGrandchild(t *testing.T) {
	useHelper(t, "grandchild")
	oldDelay := gortexWaitDelay
	gortexWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { gortexWaitDelay = oldDelay })
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	stream := startHelper(ctx, t)
	io.Copy(io.Discard, stream)
	stream.Close()
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Fatalf("returned after %s; the grandchild holds the pipe for 4s", took)
	}
}
