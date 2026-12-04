package graphquery

import (
	"context"
	"slices"
	"testing"

	"github.com/balcsida/graphnest/internal/graphartifact"
	"github.com/balcsida/graphnest/internal/graphprotocol"
)

func relevantFlowStore(queried *[]string) *relevantContextStore {
	store := &relevantContextStore{matches: []graphprotocol.DiscoveryMatch{{Entity: testEntity("root"), Score: 10}}}
	store.lookup = func(_ context.Context, q EntityQuery) ([]graphprotocol.Entity, error) {
		return []graphprotocol.Entity{testEntity(*q.Selector.Occurrence)}, nil
	}
	store.neighbors = func(_ context.Context, q EntityNeighborQuery) ([]EntityNeighbor, error) {
		*queried = append(*queried, q.Relation)
		if q.Relation != "value_flow" || q.Occurrence != "root" || q.Direction != "incoming" {
			return nil, nil
		}
		row := testNeighbor("tmp", "root", "flow")
		row.Entity = testEntity("tmp")
		row.Entity.Fact.Kind = "local"
		return []EntityNeighbor{row}, nil
	}
	return store
}

func TestRelevantContextDefaultSkipsFlowAndExplicitRequestFollowsIt(t *testing.T) {
	depth, nodes := 1, 5
	kinds := []string{"function", "local"}
	run := func(edges []string) ([]string, graphprotocol.RelevantContextResponse) {
		var queried []string
		got, err := (&Service{Store: relevantFlowStore(&queried)}).RelevantContext(t.Context(), graphprotocol.RelevantContextRequest{
			Scope: entityTestScope(), Query: "root",
			Options: graphprotocol.RelevantContextOptions{TraversalDepth: &depth, MaxNodes: &nodes, EdgeKinds: edges, NodeKinds: &kinds},
		})
		if err != nil {
			t.Fatal(err)
		}
		return queried, got
	}
	queried, got := run(nil)
	for _, flow := range []string{"arg_of", "returns_to", "value_flow"} {
		if slices.Contains(queried, flow) {
			t.Fatalf("default traversal followed %s", flow)
		}
	}
	if !slices.Contains(queried, "reads") || len(got.Nodes) != 1 {
		t.Fatalf("queried=%v nodes=%d", queried, len(got.Nodes))
	}
	_, got = run([]string{"value_flow"})
	if len(got.Nodes) != 2 || got.Nodes[1].Fact.Kind != "local" || len(got.Edges) != 1 {
		t.Fatalf("explicit value_flow: %+v", got)
	}
}

func TestRelationListCapFollowsRegistry(t *testing.T) {
	all := []string{}
	for _, r := range graphartifact.Relationships() {
		all = append(all, r.Name)
	}
	over := append(slices.Clone(all), "calls")
	if _, err := relevantOptions(graphprotocol.RelevantContextOptions{EdgeKinds: all}); err != nil {
		t.Fatalf("all relationships rejected: %v", err)
	}
	if _, err := relevantOptions(graphprotocol.RelevantContextOptions{EdgeKinds: over}); err == nil {
		t.Fatal("registry size plus one accepted")
	}
	if _, err := relationKinds(all); err != nil {
		t.Fatalf("all relationships rejected: %v", err)
	}
	if _, err := relationKinds(over); err == nil {
		t.Fatal("registry size plus one accepted")
	}
	store := &entityTestStore{neighbors: func(context.Context, EntityNeighborQuery) ([]EntityNeighbor, error) { return nil, nil }}
	store.lookup = func(_ context.Context, q EntityQuery) ([]graphprotocol.Entity, error) {
		return []graphprotocol.Entity{testEntity("a")}, nil
	}
	request := traverseTestRequest()
	request.Relations = all
	if _, err := (&Service{Store: store}).Traverse(t.Context(), request); err != nil {
		t.Fatalf("traverse rejected all relationships: %v", err)
	}
	request.Relations = over
	if _, err := (&Service{Store: store}).Traverse(t.Context(), request); err == nil {
		t.Fatal("traverse accepted registry size plus one")
	}
	request.Relations = []string{"nope"}
	if _, err := (&Service{Store: store}).Traverse(t.Context(), request); err == nil {
		t.Fatal("traverse accepted an unknown relationship")
	}
}

func TestImpactRadiusSkipsFlowRelationships(t *testing.T) {
	depth := 2
	store := &entityImpactTestStore{}
	store.lookup = func(context.Context, EntityQuery) ([]graphprotocol.Entity, error) {
		return []graphprotocol.Entity{impactEntity("target", "function", "a.ts")}, nil
	}
	var queried []string
	store.neighbors = func(_ context.Context, q EntityNeighborQuery) ([]EntityNeighbor, error) {
		queried = append(queried, q.Relation)
		return nil, nil
	}
	if _, err := (&Service{Store: store}).ImpactRadius(t.Context(), graphprotocol.EntityImpactRequest{Scope: entityTestScope(), Occurrence: "target", MaxDepth: &depth}); err != nil {
		t.Fatal(err)
	}
	for _, flow := range []string{"arg_of", "returns_to", "value_flow", "contains"} {
		if slices.Contains(queried, flow) {
			t.Fatalf("impact walked %s: %v", flow, queried)
		}
	}
	if !slices.Contains(queried, "reads") || !slices.Contains(queried, "tests") {
		t.Fatalf("impact skipped a dependency kind: %v", queried)
	}
}
