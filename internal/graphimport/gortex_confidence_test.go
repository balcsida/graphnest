package graphimport

import (
	"testing"

	graphv2 "github.com/balcsida/graphnest/internal/graphartifact/v2"
)

// Lines 900+ are unused by the fixture, so an added edge is found by its line (zero-based in the artifact).
func gortexEdgeAt(a *graphv2.Artifact, line int) *graphv2.Edge {
	for _, e := range a.Edges {
		if e.Location.GetStart().GetLine() == int32(line-1) {
			return e
		}
	}
	return nil
}

func TestConvertGortexSpeculativeEdgesAreDropped(t *testing.T) {
	ex := readGortexFixture(t)
	ex.Edges = append(ex.Edges,
		GortexEdge{Source: "demo/a.go::run", Target: "demo/b.go::helper", Kind: "calls", Origin: "speculative", File: "demo/a.go", Line: 900},
		GortexEdge{Source: "demo/a.go::run", Target: "unresolved::log", Kind: "calls", Origin: "speculative", File: "demo/a.go", Line: 901},
	)
	a, rep := convertGortexFixture(t, ex)
	if got := rep.Dropped["edge origin speculative"]; got != 2 {
		t.Errorf("dropped = %d, want 2: %v", got, rep.Dropped)
	}
	if gortexEdgeAt(a, 900) != nil {
		t.Error("speculative edge kept")
	}
	for _, r := range a.Unresolved {
		if r.Location.GetStart().GetLine() == 900 {
			t.Error("speculative edge made an unresolved reference")
		}
	}
}

func TestConvertGortexEdgeConfidence(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	tests := []struct {
		name, kind, origin string
		conf               *float64
		want               *float64
	}{
		{"lsp_resolved", "calls", "lsp_resolved", nil, f(1)},
		{"lsp_dispatch", "calls", "lsp_dispatch", nil, f(0.95)},
		{"ast_resolved", "calls", "ast_resolved", nil, f(0.9)},
		{"ast_inferred", "calls", "ast_inferred", nil, f(0.7)},
		{"text_matched", "calls", "text_matched", nil, f(0.4)},
		{"absent value_flow", "value_flow", "", nil, f(0.85)},
		{"absent arg_of", "arg_of", "", nil, f(0.7)},
		{"absent returns_to", "returns_to", "", nil, f(0.7)},
		{"absent other", "calls", "", nil, f(0.5)},
		{"unknown origin", "calls", "resolver", nil, f(0.5)},
		{"unknown origin value_flow", "value_flow", "resolver", nil, f(0.85)},
		{"numeric kept", "calls", "text_matched", f(0.8), f(0.8)},
		{"contains", "contains", "", nil, nil},
		{"defines", "defines", "lsp_resolved", nil, nil},
		{"member_of", "member_of", "ast_inferred", nil, nil},
		{"param_of", "param_of", "text_matched", nil, nil},
		{"imports", "imports", "text_matched", nil, nil},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ex := readGortexFixture(t)
			// helper is not a member of run, so containment kinds make a fresh edge too.
			ex.Edges = append(ex.Edges, GortexEdge{Source: "demo/a.go::run", Target: "demo/b.go::helper", Kind: tc.kind, Origin: tc.origin, Confidence: tc.conf, File: "demo/a.go", Line: 900 + i})
			a, _ := convertGortexFixture(t, ex)
			e := gortexEdgeAt(a, 900+i)
			if e == nil {
				t.Fatal("edge missing")
			}
			if (e.Confidence == nil) != (tc.want == nil) || e.Confidence != nil && *e.Confidence != *tc.want {
				t.Errorf("confidence = %v, want %v", e.Confidence, tc.want)
			}
		})
	}
}
