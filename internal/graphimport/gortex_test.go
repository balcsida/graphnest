package graphimport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/balcsida/graphnest/internal/graphartifact"
	graphv2 "github.com/balcsida/graphnest/internal/graphartifact/v2"
)

const gortexFixture = "testdata/gortex.graphml"

var gortexTree = map[string][]byte{"a.go": []byte("package demo\n"), "b.go": []byte("package demo\n\nfunc helper() {}\n")}

func readGortexFixture(t *testing.T) *GortexExport {
	t.Helper()
	data, err := os.ReadFile(gortexFixture)
	if err != nil {
		t.Fatal(err)
	}
	ex, err := ReadGortex(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return ex
}

func convertGortexFixture(t *testing.T, ex *GortexExport) (*graphv2.Artifact, *GortexReport) {
	t.Helper()
	g := (&fakeGit{}).withTree(t, gortexTree)
	a, rep, err := ConvertGortex(context.Background(), g, ".", ex, GortexOptions{Repository: "7", Commit: strings.Repeat("a", 40), Prefix: "demo", ProducerVersion: "1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	return a, rep
}

type gortexView struct {
	byID map[string]*graphv2.Node
	ids  map[string]string // occurrence -> source id
}

func viewOf(a *graphv2.Artifact) gortexView {
	v := gortexView{byID: map[string]*graphv2.Node{}, ids: map[string]string{}}
	for _, n := range a.Nodes {
		v.byID[n.SourceId] = n
		v.ids[n.Occurrence] = n.SourceId
	}
	return v
}

// edges returns "source -kind-> target" for every artifact edge.
func (v gortexView) edges(a *graphv2.Artifact) []string {
	var out []string
	for _, e := range a.Edges {
		r, _ := graphartifact.RelationshipFromWire(e.Kind)
		out = append(out, v.ids[e.Source]+" -"+r.Name+"-> "+v.ids[e.Target])
	}
	return out
}

func TestConvertGortexNodes(t *testing.T) {
	a, rep := convertGortexFixture(t, readGortexFixture(t))
	v := viewOf(a)
	kinds := map[string]string{
		"demo/a.go": "file", "demo::pkg": "namespace", "demo/a.go::Server": "struct", "demo/a.go::Greeter": "interface",
		"demo/a.go::Trait": "trait", "demo/a.go::Mode": "class", "demo/a.go::Kind": "enum", "demo/a.go::Alias": "type_alias",
		"demo/a.go::Wrap": "type_alias", "demo/a.go::Comp": "component", "demo/a.go::Msg": "struct", "demo/a.go::Tbl": "struct",
		"demo/a.go::Plain": "class", "demo/a.go::Odd": "class", "demo/a.go::Deprecated": "class", "demo/a.go::Server.Start": "method",
		"demo/a.go::run": "function", "demo/a.go::run#param:ctx": "parameter", "demo/a.go::run#local:err@+5": "local",
		"demo/b.go::Tail": "column", "demo::builtin::go::append": "builtin",
	}
	for id, kind := range kinds {
		if n := v.byID[id]; n == nil || n.Kind != kind {
			t.Errorf("%s: %v", id, n)
		}
	}
	for _, id := range []string{"demo/a.go::notes", "demo/ghost.go", "demo/ghost.go::Ghost", "other/x.go::X", "unresolved::log", "external::fmt"} {
		if v.byID[id] != nil {
			t.Errorf("%s must not be a node", id)
		}
	}
	if rep.Nodes != 24 || len(a.Nodes) != 24 || rep.Files != 2 {
		t.Errorf("nodes %d/%d files %d", rep.Nodes, len(a.Nodes), rep.Files)
	}
	start := v.byID["demo/a.go::Server.Start"]
	if start.Occurrence == start.SourceId || len(start.Occurrence) != 24 || start.GetPath() != "a.go" || start.QualifiedName != "demo.Server.Start" ||
		start.GetDocumentation() != "Start runs." || start.GetSignature() != "func (s *Server) Start()" || start.GetVisibility() != "public" ||
		start.Location.Start.GetLine() != 19 || start.Location.End.GetLine() != 29 || start.Location.Path != nil || len(start.Extensions) != 0 {
		t.Errorf("%+v", start)
	}
	if got := v.byID["demo/a.go::run"].GetSignature(); got != "func run(ctx)" {
		t.Errorf("search_signature fallback: %q", got)
	}
	if n := v.byID["demo::pkg"]; n.Path != nil || n.Location != nil {
		t.Errorf("node without a file: %+v", n)
	}
	sum := sha256.Sum256(gortexTree["b.go"])
	if len(a.Files) != 2 || a.Files[1].Path != "b.go" || a.Files[1].ContentHash != hex.EncodeToString(sum[:]) || a.Files[1].Size != int64(len(gortexTree["b.go"])) || a.Files[1].Language != "go" {
		t.Errorf("files %+v", a.Files)
	}
	if !slices.Equal(rep.NotInCommit, []string{"ghost.go"}) {
		t.Errorf("not in commit %v", rep.NotInCommit)
	}
	if p := a.Producer; p.Name != "gortex" || p.Version != "1.2.3" || p.Configuration != "graphml" {
		t.Errorf("producer %+v", p)
	}
}

func TestConvertGortexEdges(t *testing.T) {
	a, rep := convertGortexFixture(t, readGortexFixture(t))
	v := viewOf(a)
	got := v.edges(a)
	slices.Sort(got)
	want := []string{
		"demo/a.go -contains-> demo/a.go::Server",
		"demo/a.go -contains-> demo/a.go::Plain",
		"demo/a.go -contains-> demo/a.go::run",
		"demo/a.go::Deprecated -decorates-> demo/a.go::run",
		"demo/a.go::Server -contains-> demo/a.go::Server.Start",
		"demo/a.go::run -calls-> demo/a.go::Server.Start",
		"demo/a.go::run -calls-> demo/a.go::Server.Start",
		"demo/a.go::run -calls-> demo/a.go::Server.Start",
		"demo/a.go::run -calls-> demo/b.go::helper",
		"demo/a.go::run -calls-> demo::builtin::go::append",
		"demo/a.go::run -receives-> demo/a.go::Greeter",
		"demo/a.go::run -type_of-> demo/a.go::Server",
		"demo/a.go::run -writes-> demo/a.go::run#local:err@+5",
		"demo/a.go::run#local:err@+5 -value_flow-> demo/a.go::run#local:out@+6",
		"demo/a.go::run -contains-> demo/a.go::run#param:ctx",
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("edges\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	seen := map[string]bool{}
	for _, e := range a.Edges {
		if seen[e.Occurrence] || e.SourceId != "" || len(e.Extensions) != 0 {
			t.Errorf("edge %+v", e)
		}
		seen[e.Occurrence] = true
		src, tgt := v.ids[e.Source], v.ids[e.Target]
		switch {
		case tgt == "demo/b.go::helper":
			if e.Location.GetPath() != "b.go" || e.Location.Start.GetLine() != 42 {
				t.Errorf("cross-file edge location %+v", e.Location)
			}
		case tgt == "demo/a.go::Server.Start" && src == "demo/a.go::run":
			if e.Location.Path != nil || e.Location.Start.GetLine() != 41 || e.GetConfidence() != 0.9 || e.GetProvenance() != "resolver" {
				t.Errorf("call edge %+v", e)
			}
		case tgt == "demo/a.go::run#local:out@+6":
			if e.GetConfidence() != 0.85 {
				t.Errorf("out-of-range confidence kept, want the value_flow tier score: %v", e.Confidence)
			}
		case tgt == "demo/a.go::Server" && src == "demo/a.go::run":
			if e.Location != nil {
				t.Errorf("edge without line: %+v", e.Location)
			}
		}
	}
	if len(a.Unresolved) != 2 || rep.Unresolved != 2 {
		t.Fatalf("unresolved %+v", a.Unresolved)
	}
	for _, r := range a.Unresolved {
		if v.ids[r.Source] != "demo/a.go::run" || r.SourceId != "" || r.Occurrence == "" || r.GetPath() != "a.go" || r.Location.Path != nil {
			t.Errorf("unresolved %+v", r)
		}
		if (r.Name != "log" || r.Kind != "calls" || r.Location.Start.GetLine() != 43) && (r.Name != "fmt" || r.Kind != "imports" || r.Location.Start.GetLine() != 2) {
			t.Errorf("unresolved %+v", r)
		}
	}
	wantDropped := map[string]int{
		"node in other repository prefix":                                             1,
		"node kind doc":                                                               1,
		"node not in commit":                                                          2,
		"edge kind accesses_field":                                                    1,
		"edge endpoint missing from the export":                                       1,
		"edge in other repository prefix":                                             1,
		"edge endpoint dropped: node kind doc":                                        1,
		"edge endpoint dropped: node not in commit":                                   2,
		"contains repeated: collapsed into one edge":                                  1,
		"contains skipped: the node has another parent":                               1,
		"unresolved reference with a reversed kind":                                   1,
		"edge from an unresolved or external node":                                    1,
		"contains from a file skipped: the member has a member_of or param_of parent": 1,
		"attribute omitted: edge confidence not representable":                        1,
	}
	if len(rep.Dropped) != len(wantDropped) {
		t.Errorf("dropped %v", rep.Dropped)
	}
	for reason, n := range wantDropped {
		if rep.Dropped[reason] != n {
			t.Errorf("dropped[%q] = %d, want %d (all: %v)", reason, rep.Dropped[reason], n, rep.Dropped)
		}
	}
	if rep.EdgeKinds["calls"] != 5 || rep.EdgeKinds["contains"] != 5 || rep.Edges != 15 {
		t.Errorf("edge kinds %v", rep.EdgeKinds)
	}
}

func TestConvertGortexValidatesAndRoundTrips(t *testing.T) {
	a, _ := convertGortexFixture(t, readGortexFixture(t))
	hash, err := graphartifact.SemanticHashV2(a, graphartifact.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	a.ContentHash = hash
	if err := graphartifact.ValidateV2(a, graphartifact.Limits{}); err != nil {
		t.Fatal(err)
	}
	data, err := graphartifact.MarshalV2(a, graphartifact.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	back, err := graphartifact.ParseV2(data, graphartifact.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	again, err := graphartifact.MarshalV2(back, graphartifact.Limits{})
	if err != nil || !bytes.Equal(data, again) {
		t.Fatalf("round trip differs: %v", err)
	}
}

func TestConvertGortexIsDeterministic(t *testing.T) {
	first, _ := convertGortexFixture(t, readGortexFixture(t))
	ex := readGortexFixture(t)
	slices.Reverse(ex.Nodes)
	slices.Reverse(ex.Edges)
	second, _ := convertGortexFixture(t, ex)
	a, err1 := graphartifact.MarshalV2(first, graphartifact.Limits{})
	b, err2 := graphartifact.MarshalV2(second, graphartifact.Limits{})
	if err1 != nil || err2 != nil || !bytes.Equal(a, b) {
		t.Fatalf("artifacts differ: %v %v", err1, err2)
	}
	third, _ := convertGortexFixture(t, readGortexFixture(t))
	if c, _ := graphartifact.MarshalV2(third, graphartifact.Limits{}); !bytes.Equal(a, c) {
		t.Fatal("two runs differ")
	}
}

func TestConvertGortexPrefix(t *testing.T) {
	g := (&fakeGit{}).withTree(t, gortexTree)
	for _, prefix := range []string{"", "nope"} {
		_, _, err := ConvertGortex(context.Background(), g, ".", readGortexFixture(t), GortexOptions{Repository: "7", Commit: strings.Repeat("a", 40), Prefix: prefix})
		if err == nil || !strings.Contains(err.Error(), "demo, other") {
			t.Fatalf("%q: %v", prefix, err)
		}
	}
}

func TestConvertGortexRejectsDuplicateNodeID(t *testing.T) {
	ex := readGortexFixture(t)
	ex.Nodes = append(ex.Nodes, ex.Nodes[0])
	g := (&fakeGit{}).withTree(t, gortexTree)
	if _, _, err := ConvertGortex(context.Background(), g, ".", ex, GortexOptions{Repository: "7", Commit: strings.Repeat("a", 40), Prefix: "demo"}); err == nil {
		t.Fatal("duplicate node id accepted")
	}
}

func TestReadGortexRejects(t *testing.T) {
	header := `<?xml version="1.0"?><graphml xmlns="http://graphml.graphdrawing.org/xmlns">`
	keys := `<key id="kind" for="node"/><key id="edge_kind" for="edge"/>`
	for name, input := range map[string]string{
		"malformed":      header + keys + `<graph><node id="a" =></graph></graphml>`,
		"not graphml":    `<html></html>`,
		"not xml":        `hello`,
		"empty":          ``,
		"other graphml":  header + `<key id="d0" for="node"/><graph><node id="a"/></graph></graphml>`,
		"no edge kind":   header + `<key id="kind" for="node"/><graph></graph></graphml>`,
		"truncated":      header + keys + `<graph><node id="a"><data key="kind">file</data></node>`,
		"truncated edge": header + keys + `<graph><edge source="a" target="b"><data key="edge_kind">calls</da`,
	} {
		if _, err := ReadGortex(strings.NewReader(input)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestReadGortexRepairsQuotesInIDs(t *testing.T) {
	input := `<graphml><key id="kind" for="node"/><key id="edge_kind" for="edge"/><graph>
    <node id="a::CMD ["x"] & more">
      <data key="kind">variable</data>
    </node>
    <node id="b"><data key="kind">function</data></node>
    <node id="unresolved::<-chan int">
      <data key="kind">unresolved</data>
    </node>
    <edge id="e0" source="a::CMD ["x"] & more" target="b">
      <data key="edge_kind">calls</data>
    </edge>
    <edge id="e1" source="b" target="a::CMD ["x"] & more">
      <data key="edge_kind">calls</data>
    </edge></graph></graphml>`
	ex, err := ReadGortex(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	const id = `a::CMD ["x"] & more`
	if len(ex.Nodes) != 3 || ex.Nodes[2].ID != "unresolved::<-chan int" || ex.Nodes[0].ID != id || len(ex.Edges) != 2 || ex.Edges[0].Source != id || ex.Edges[0].Target != "b" || ex.Edges[1].Source != "b" || ex.Edges[1].Target != id {
		t.Fatalf("%+v", ex)
	}
}

func TestReadGortexIgnoresUnknownKeysAndMeta(t *testing.T) {
	input := `<graphml><key id="kind" for="node"/><key id="edge_kind" for="edge"/><graph>
<node id="n"><data key="kind">function</data><data key="mystery">x</data><data key="node_meta">{"clone_sig":[1,2,3],"visibility":"public"}</data></node>
<node id="m"><data key="kind">function</data><data key="node_meta">not json</data></node>
<edge source="n" target="m"><data key="edge_kind">calls</data><data key="mystery">y</data><data key="confidence">0.5</data></edge></graph></graphml>`
	ex, err := ReadGortex(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(ex.Nodes) != 2 || ex.Nodes[0].Visibility != "public" || ex.BadMeta != 1 || len(ex.Edges) != 1 || *ex.Edges[0].Confidence != 0.5 {
		t.Fatalf("%+v", ex)
	}
}

func TestReadGortexFailsOnAmbiguousEdgeTag(t *testing.T) {
	for name, edge := range map[string]string{
		"target": `<edge id="e0" source="a" target="b" target="c">`,
		"source": `<edge id="e0" source="a" source="b" target="c">`,
	} {
		input := "<graphml><key id=\"kind\" for=\"node\"/><key id=\"edge_kind\" for=\"edge\"/><graph>\n<node id=\"a\"><data key=\"kind\">function</data></node>\n" +
			edge + "<data key=\"edge_kind\">calls</data></edge></graph></graphml>"
		input = strings.Replace(input, edge+"<data", edge+"\n<data", 1)
		_, err := ReadGortex(strings.NewReader(input))
		if err == nil || !strings.Contains(err.Error(), "line 3") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestConvertGortexContainmentIsATree(t *testing.T) {
	a, _ := convertGortexFixture(t, readGortexFixture(t))
	v := viewOf(a)
	parents := map[string][]string{}
	for _, e := range a.Edges {
		if r, _ := graphartifact.RelationshipFromWire(e.Kind); r.Name == "contains" {
			parents[v.ids[e.Target]] = append(parents[v.ids[e.Target]], v.ids[e.Source])
		}
	}
	for id, p := range parents {
		if len(p) != 1 {
			t.Errorf("%s has parents %v", id, p)
		}
	}
	if p := parents["demo/a.go::run"]; len(p) != 1 || p[0] != "demo/a.go" {
		t.Errorf("repeated defines: %v", p)
	}
	for _, e := range a.Edges {
		if v.ids[e.Target] == "demo/a.go::run" && e.Location.Start.GetLine() != 39 {
			t.Errorf("repeat kept line %d, want the smallest (39)", e.Location.Start.GetLine())
		}
	}
	// Server and Greeter both claim Start through member_of; the smaller occurrence wins, never the file.
	want := "demo/a.go::Server"
	if v.byID[want].Occurrence > v.byID["demo/a.go::Greeter"].Occurrence {
		want = "demo/a.go::Greeter"
	}
	if p := parents["demo/a.go::Server.Start"]; len(p) != 1 || p[0] != want {
		t.Errorf("Start parent %v, want %s", p, want)
	}
	// Plain's member_of parent is not in the commit, so the file edge stays.
	if p := parents["demo/a.go::Plain"]; len(p) != 1 || p[0] != "demo/a.go" {
		t.Errorf("Plain parent %v", p)
	}
}

func TestConvertGortexOverlongFields(t *testing.T) {
	long := strings.Repeat("x", graphartifact.DefaultMaxIdentifierBytes+1)
	ex := readGortexFixture(t)
	for i := range ex.Nodes {
		switch ex.Nodes[i].ID {
		case "demo/a.go::run":
			ex.Nodes[i].Signature = long
		case "demo/b.go::helper":
			ex.Nodes[i].Name = long
		}
	}
	a, rep := convertGortexFixture(t, ex)
	if err := graphartifact.ValidateV2(a, graphartifact.Limits{}); err != nil {
		t.Fatal(err)
	}
	v := viewOf(a)
	if n := v.byID["demo/a.go::run"]; n == nil || n.Signature != nil {
		t.Errorf("run: %+v", n)
	}
	if v.byID["demo/b.go::helper"] != nil {
		t.Error("node with an over-long name kept")
	}
	if rep.Dropped["node name too long"] != 1 || rep.Dropped["attribute omitted: node signature too long"] != 1 {
		t.Errorf("dropped %v", rep.Dropped)
	}
}

func TestConvertGortexEdgeOccurrencesSurviveHashCollisions(t *testing.T) {
	defer func(n int) { gortexHashBytes = n }(gortexHashBytes)
	gortexHashBytes = 1 // 256 values for 600 edges: collisions are certain
	ex := readGortexFixture(t)
	for line := 1; line <= 600; line++ {
		ex.Edges = append(ex.Edges, GortexEdge{Source: "demo/a.go::run", Target: "demo/b.go::helper", Kind: "calls", Line: 100 + line})
	}
	first, _ := convertGortexFixture(t, ex)
	if err := graphartifact.ValidateV2(first, graphartifact.Limits{}); err != nil {
		t.Fatal(err)
	}
	slices.Reverse(ex.Edges)
	second, _ := convertGortexFixture(t, ex)
	x, err1 := graphartifact.MarshalV2(first, graphartifact.Limits{})
	y, err2 := graphartifact.MarshalV2(second, graphartifact.Limits{})
	if err1 != nil || err2 != nil || !bytes.Equal(x, y) {
		t.Fatalf("collision handling depends on input order: %v %v", err1, err2)
	}
}
