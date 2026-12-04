//go:build integration

package postgres

import (
	"fmt"
	"slices"
	"testing"

	"github.com/balcsida/graphnest/internal/graphartifact"
	graphv2 "github.com/balcsida/graphnest/internal/graphartifact/v2"
	"github.com/balcsida/graphnest/internal/graphprotocol"
	"github.com/balcsida/graphnest/internal/graphquery"
	"google.golang.org/protobuf/proto"
)

func flowKindsArtifact() *graphv2.Artifact {
	a := storageV2Artifact()
	a.ContentHash, a.Nodes, a.Edges, a.Files, a.Unresolved = nil, nil, nil, nil, nil
	for i, path := range []string{"a.ts", "b.ts", "c.ts", "d.ts", "t.test.ts", "types.d.ts"} {
		a.Files = append(a.Files, &graphv2.File{Path: path, ContentHash: fmt.Sprintf("%064x", i+1), Language: "typescript"})
	}
	node := func(occurrence, kind, name, path string) {
		a.Nodes = append(a.Nodes, &graphv2.Node{SourceId: occurrence, Occurrence: occurrence, Kind: kind, Name: name, Path: proto.String(path), Language: "typescript"})
	}
	node("fa", "function", "alpha", "a.ts")
	node("fb", "function", "bravo", "b.ts")
	node("fc", "function", "charlie", "c.ts")
	node("fd", "function", "delta", "d.ts")
	node("ft", "function", "testAlpha", "t.test.ts")
	node("loc", "local", "tmpvar", "a.ts")
	node("clos", "closure", "tmpclosure", "a.ts")
	node("tp", "type_parameter", "TParam", "a.ts")
	node("bi", "builtin", "tmpbuiltin", "a.ts")
	node("iface", "interface", "Shape", "types.d.ts")
	node("iloc", "local", "shapeLocal", "types.d.ts")
	edge := func(occurrence, source, target string, kind graphv2.EdgeKind) {
		a.Edges = append(a.Edges, &graphv2.Edge{Occurrence: occurrence, Source: source, Target: target, Kind: kind})
	}
	edge("flow-bc", "fb", "fc", graphv2.EdgeKind_EDGE_KIND_VALUE_FLOW)
	edge("arg-loc", "loc", "fc", graphv2.EdgeKind_EDGE_KIND_ARG_OF)
	edge("ret-tc", "fc", "fa", graphv2.EdgeKind_EDGE_KIND_RETURNS_TO)
	edge("call-cb", "fc", "fb", graphv2.EdgeKind_EDGE_KIND_CALLS)
	edge("reads-ad", "fa", "fd", graphv2.EdgeKind_EDGE_KIND_READS)
	edge("tests-ta", "ft", "fa", graphv2.EdgeKind_EDGE_KIND_TESTS)
	edge("flow-iloc", "iloc", "iface", graphv2.EdgeKind_EDGE_KIND_VALUE_FLOW)
	return a
}

func TestGraphFlowRelationshipsAreNotFileDependencies(t *testing.T) {
	a := flowKindsArtifact()
	store, service, scope := fileDependencyService(t, a)
	pairs, err := service.FileDependencyPairs(t.Context(), graphprotocol.FileDependencyRequest{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, pair := range pairs.Pairs {
		got = append(got, pair.Source+">"+pair.Target)
	}
	if want := []string{"a.ts>d.ts", "c.ts>b.ts", "t.test.ts>a.ts"}; !slices.Equal(got, want) {
		t.Fatalf("pairs=%v want=%v", got, want)
	}
	for _, path := range []string{"b.ts", "c.ts"} {
		for name, call := range map[string]func() (graphprotocol.FileDependencyResponse, error){
			"dependencies": func() (graphprotocol.FileDependencyResponse, error) {
				return service.FileDependencies(t.Context(), graphprotocol.FileDependencyRequest{Scope: scope, Paths: []string{path}})
			},
			"dependents": func() (graphprotocol.FileDependencyResponse, error) {
				return service.FileDependents(t.Context(), graphprotocol.FileDependencyRequest{Scope: scope, Paths: []string{path}})
			},
		} {
			response, err := call()
			if err != nil {
				t.Fatal(err)
			}
			want := map[string][]string{"b.ts/dependents": {"c.ts"}, "c.ts/dependencies": {"b.ts"}}[path+"/"+name]
			if !slices.Equal(response.Files, want) {
				t.Fatalf("%s of %s=%v want=%v", name, path, response.Files, want)
			}
		}
	}
	cycles, err := service.CircularDependencies(t.Context(), graphprotocol.FileDependencyRequest{Scope: scope})
	if err != nil || len(cycles.Cycles) != 0 {
		t.Fatalf("cycles=%v err=%v", cycles.Cycles, err)
	}
	affected := func(changed string) []string {
		response, err := service.AffectedTests(t.Context(), graphprotocol.AffectedTestsRequest{Scope: scope, ChangedFiles: []string{changed}})
		if err != nil {
			t.Fatal(err)
		}
		return response.AffectedTests
	}
	if got := affected("a.ts"); !slices.Equal(got, []string{"t.test.ts"}) {
		t.Fatalf("a.ts affects %v", got)
	}
	if got := affected("c.ts"); len(got) != 0 {
		t.Fatalf("a flow edge made c.ts affect %v", got)
	}

	snapshot := graphquery.QuerySnapshot{RepositoryID: scope.SelectedRepositoryID, UploadID: 0, Commit: a.Commit}
	snapshot.UploadID = uploadIDFor(t, store, snapshot.RepositoryID)
	top, err := store.QueryTopDependedOn(t.Context(), graphquery.AggregateLimitQuery{Snapshot: snapshot, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range top {
		if row.NodeID == "fc" || row.NodeID == "iface" {
			t.Fatalf("flow edge counted as dependents: %+v", top)
		}
	}
	modules, err := service.ModuleAggregation(t.Context(), graphprotocol.ModuleAggregationRequest{Scope: scope, Kinds: []string{"reads", "value_flow", "arg_of"}, Assignments: []graphprotocol.ModuleAssignment{
		{FilePath: "a.ts", Module: "A"}, {FilePath: "b.ts", Module: "B"}, {FilePath: "c.ts", Module: "C"}, {FilePath: "d.ts", Module: "D"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	rows := modules.Links
	if len(rows) != 1 || rows[0].Kind != "reads" {
		t.Fatalf("module coupling counted a flow edge: %+v", rows)
	}
}

func uploadIDFor(t *testing.T, store *Store, repositoryID int64) int64 {
	t.Helper()
	var id int64
	if err := store.pool.QueryRow(t.Context(), `select max(id) from graph_uploads where repository_id=$1 and schema_version=2`, repositoryID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestGraphAuxiliaryNodesStayOutOfSearchAndDeclarations(t *testing.T) {
	a := flowKindsArtifact()
	store, service, scope := fileDependencyService(t, a)
	snapshot := graphquery.QuerySnapshot{RepositoryID: scope.SelectedRepositoryID, UploadID: uploadIDFor(t, store, scope.SelectedRepositoryID), Commit: a.Commit}
	snapshots := []graphquery.QuerySnapshot{snapshot}

	for _, name := range []string{"tmpvar", "tmpclosure", "TParam", "tmpbuiltin"} {
		symbols, err := store.symbolsV2(t.Context(), graphquery.SymbolQuery{Snapshots: snapshots, Name: name, Limit: 10})
		if err != nil || len(symbols) != 0 {
			t.Fatalf("symbol search for %s=%+v err=%v", name, symbols, err)
		}
		found, err := service.Discover(t.Context(), graphprotocol.DiscoverRequest{Scope: scope, Query: name, Symbols: []string{name}})
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range found.Matches {
			if graphartifact.AuxiliaryNodeKind(match.Entity.Fact.GetKind()) {
				t.Fatalf("discovery for %s returned %s", name, match.Entity.Fact.GetKind())
			}
		}
	}
	var rows int
	if err := store.pool.QueryRow(t.Context(), `select count(*) from graph_v2_discovery where upload_id=$1 and kind=any($2::text[])`, snapshot.UploadID, graphartifact.AuxiliaryNodeKinds()).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("auxiliary discovery rows=%d err=%v", rows, err)
	}
	if err := store.pool.QueryRow(t.Context(), `select count(*) from graph_v2_discovery where upload_id=$1`, snapshot.UploadID).Scan(&rows); err != nil || rows != 6 {
		t.Fatalf("discovery rows=%d err=%v", rows, err)
	}

	classified, err := store.ClassifyFiles(t.Context(), graphquery.FileClassificationQuery{Snapshots: snapshots, Paths: []string{"types.d.ts"}})
	if err != nil || len(classified) != 1 || !classified[0].Ambient {
		t.Fatalf("a local counted as a declaration: %+v err=%v", classified, err)
	}
	ambiguous, err := store.QueryAggregateNames(t.Context(), graphquery.AggregateNamesQuery{Snapshot: snapshot, Operation: "ambiguous", Values: []string{"tmpvar"}, Limit: 10})
	if err != nil || len(ambiguous) != 0 {
		t.Fatalf("ambiguous=%v err=%v", ambiguous, err)
	}

	byOccurrence, err := store.QueryEntities(t.Context(), graphquery.EntityQuery{Snapshots: snapshots, Selector: graphprotocol.EntitySelector{Occurrence: proto.String("loc")}, Limit: 2})
	if err != nil || len(byOccurrence) != 1 || byOccurrence[0].Fact.Kind != "local" {
		t.Fatalf("lookup by occurrence=%+v err=%v", byOccurrence, err)
	}
	symbols, err := store.symbolsV2(t.Context(), graphquery.SymbolQuery{Snapshots: snapshots, UID: legacySymbolPrefix + "loc", Limit: 2})
	if err != nil || len(symbols) != 1 {
		t.Fatalf("symbol lookup by uid=%+v err=%v", symbols, err)
	}
	neighbors, err := store.EntityNeighbors(t.Context(), graphquery.EntityNeighborQuery{Snapshot: snapshot, Occurrence: "fc", Relation: "arg_of", Direction: "incoming", Limit: 10})
	if err != nil || len(neighbors) != 1 || neighbors[0].Entity.Fact.Kind != "local" {
		t.Fatalf("flow neighbors=%+v err=%v", neighbors, err)
	}
}

func TestGraphAuxiliaryAndFlowReadersSkipDataflow(t *testing.T) {
	a := flowKindsArtifact()
	node := func(occurrence, kind, name, path string) *graphv2.Node {
		n := &graphv2.Node{SourceId: occurrence, Occurrence: occurrence, Kind: kind, Name: name, Path: proto.String(path), Language: "typescript"}
		a.Nodes = append(a.Nodes, n)
		return n
	}
	edge := func(occurrence, source, target string, kind graphv2.EdgeKind) {
		a.Edges = append(a.Edges, &graphv2.Edge{Occurrence: occurrence, Source: source, Target: target, Kind: kind})
	}
	node("ffile", "file", "a.ts", "a.ts")
	edge("file-calls-fb", "ffile", "fb", graphv2.EdgeKind_EDGE_KIND_CALLS)
	edge("flow-into-iface", "fa", "iface", graphv2.EdgeKind_EDGE_KIND_VALUE_FLOW)
	for _, caller := range []string{"fa", "fb", "fd"} {
		edge("builtin-"+caller, caller, "bi", graphv2.EdgeKind_EDGE_KIND_CALLS)
	}
	for _, reader := range []string{"fa", "fb"} {
		edge("local-"+reader, reader, "loc", graphv2.EdgeKind_EDGE_KIND_READS)
	}
	for _, n := range a.Nodes {
		if n.Occurrence == "fa" || n.Occurrence == "loc" {
			n.IsExported = proto.Bool(true)
		}
	}
	store, _, scope := fileDependencyService(t, a)
	snapshot := graphquery.QuerySnapshot{RepositoryID: scope.SelectedRepositoryID, UploadID: uploadIDFor(t, store, scope.SelectedRepositoryID), Commit: a.Commit}
	snapshots := []graphquery.QuerySnapshot{snapshot}

	top, err := store.QueryTopDependedOn(t.Context(), graphquery.AggregateLimitQuery{Snapshot: snapshot, Limit: 20})
	if err != nil || len(top) == 0 {
		t.Fatalf("top depended-on=%+v err=%v", top, err)
	}
	for _, row := range top {
		if row.NodeID == "bi" || row.NodeID == "loc" {
			t.Fatalf("auxiliary node ranked as depended-on: %+v", top)
		}
	}

	files, err := store.QueryTopCallingFiles(t.Context(), graphquery.AggregateLimitQuery{Snapshot: snapshot, Limit: 10})
	if err != nil || len(files) != 1 || files[0].FilePath != "a.ts" || files[0].Calls != 1 || files[0].Reaches != 2 {
		t.Fatalf("top calling files=%+v err=%v (flow edges must not count as reach)", files, err)
	}

	entities := func(selector graphprotocol.EntitySelector) []string {
		found, err := store.QueryEntities(t.Context(), graphquery.EntityQuery{Snapshots: snapshots, Selector: selector, Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		result := []string{}
		for _, entity := range found {
			result = append(result, entity.Fact.Occurrence)
		}
		return result
	}
	if got := entities(graphprotocol.EntitySelector{Path: proto.String("a.ts")}); !slices.Equal(got, []string{"fa", "ffile"}) {
		t.Fatalf("path listing=%v", got)
	}
	if got := entities(graphprotocol.EntitySelector{Path: proto.String("a.ts"), Kind: "local"}); !slices.Equal(got, []string{"loc"}) {
		t.Fatalf("explicit auxiliary kind=%v", got)
	}
	if got := entities(graphprotocol.EntitySelector{Name: proto.String("tmpvar")}); !slices.Equal(got, []string{"loc"}) {
		t.Fatalf("exact name=%v", got)
	}
	if got := entities(graphprotocol.EntitySelector{Occurrence: proto.String("clos")}); !slices.Equal(got, []string{"clos"}) {
		t.Fatalf("occurrence=%v", got)
	}

	exported := true
	listed, err := store.QueryAnalysisEntities(t.Context(), graphquery.AnalysisEntityQuery{Snapshot: snapshot, Paths: []string{"a.ts"}, Exported: &exported, Limit: 20})
	if err != nil || len(listed) != 1 || listed[0].Fact.Occurrence != "fa" {
		t.Fatalf("exported symbols=%+v err=%v", listed, err)
	}

	classified, err := store.ClassifyFiles(t.Context(), graphquery.FileClassificationQuery{Snapshots: snapshots, Paths: []string{"types.d.ts"}})
	if err != nil || len(classified) != 1 || !classified[0].Ambient {
		t.Fatalf("a cross-file flow edge made types.d.ts non-ambient: %+v err=%v", classified, err)
	}

	var usage int
	var ambient bool
	if err = store.pool.QueryRow(t.Context(), `select usage_count,ambient from graph_v2_discovery where upload_id=$1 and original_name=$2::bytea`, snapshot.UploadID, []byte("Shape")).Scan(&usage, &ambient); err != nil || usage != 0 || !ambient {
		t.Fatalf("flow edges counted as usage=%d or as incoming to an ambient file=%v err=%v", usage, ambient, err)
	}
}
