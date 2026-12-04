package graphartifact

import (
	"slices"

	graphv2 "github.com/balcsida/graphnest/internal/graphartifact/v2"
)

// Relationship is the common wire, API-name and display contract. Every relation
// is directed source -> target; Incoming labels describe the reverse view.
// Every relationship but a flow one reads "source depends on target". A flow
// edge points from where a value comes from to where it goes, the opposite
// direction, so an analysis that treats edges as dependencies must skip it.
type Relationship struct {
	Kind                     EdgeKind
	Name, Outgoing, Incoming string
	Flow                     bool
}

var relationships = [...]Relationship{
	{EdgeContains, "contains", "contains", "contained by", false},
	{EdgeImports, "imports", "imports", "imported by", false},
	{EdgeReferences, "references", "references", "referenced by", false},
	{EdgeCalls, "calls", "calls", "called by", false},
	{EdgeExtends, "extends", "extends", "extended by", false},
	{EdgeImplements, "implements", "implements", "implemented by", false},
	{EdgeExports, "exports", "exports", "exported by", false},
	{EdgeTypeOf, "type_of", "has type", "type of", false},
	{EdgeReturns, "returns", "returns", "returned by", false},
	{EdgeInstantiates, "instantiates", "instantiates", "instantiated by", false},
	{EdgeOverrides, "overrides", "overrides", "overridden by", false},
	{EdgeDecorates, "decorates", "decorates", "decorated by", false},
	{EdgeNavigates, "navigates", "navigates to", "navigated from", false},
	{EdgeReads, "reads", "reads", "read by", false},
	{EdgeWrites, "writes", "writes", "written by", false},
	{EdgeCaptures, "captures", "captures", "captured by", false},
	{EdgeThrows, "throws", "throws", "thrown by", false},
	{EdgeSpawns, "spawns", "spawns", "spawned by", false},
	{EdgeSends, "sends", "sends on", "sent on by", false},
	{EdgeReceives, "receives", "receives on", "received on by", false},
	{EdgeTests, "tests", "tests", "tested by", false},
	{EdgeComposes, "composes", "composes", "composed into", false},
	{EdgeAliases, "aliases", "aliases", "aliased by", false},
	{EdgeRenders, "renders", "renders", "rendered by", false},
	{EdgeQueries, "queries", "queries", "queried by", false},
	{EdgeReadsColumn, "reads_column", "reads column", "column read by", false},
	{EdgeWritesColumn, "writes_column", "writes column", "column written by", false},
	{EdgeArgOf, "arg_of", "argument of", "takes argument", true},
	{EdgeReturnsTo, "returns_to", "returns to", "receives return of", true},
	{EdgeValueFlow, "value_flow", "flows to", "flows from", true},
}

// Relationships returns a copy so callers cannot mutate the validation registry.
func Relationships() []Relationship { return append([]Relationship(nil), relationships[:]...) }

// ParseRelationship validates an API or producer name without aliases.
func ParseRelationship(name string) (Relationship, bool) {
	for _, r := range relationships {
		if r.Name == name {
			return r, true
		}
	}
	return Relationship{}, false
}

// RelationshipFromWire checks the full enum width before narrowing.
func RelationshipFromWire(kind graphv2.EdgeKind) (Relationship, bool) {
	if kind < 1 || int64(kind) > int64(len(relationships)) {
		return Relationship{}, false
	}
	return relationships[int(kind)-1], true
}

func (r Relationship) WireKind() graphv2.EdgeKind { return graphv2.EdgeKind(r.Kind) }

var nodeKinds = []string{"repository", "symbol", "file", "module", "class", "struct", "interface", "trait", "protocol", "function", "method", "property", "field", "variable", "constant", "enum", "enum_member", "type_alias", "namespace", "parameter", "import", "export", "route", "component", "union", "closure", "local", "type_parameter", "builtin", "table", "column"}

// NodeKinds returns every node kind the v2 contract accepts.
func NodeKinds() []string { return slices.Clone(nodeKinds) }

func validV2NodeKind(kind string) bool { return slices.Contains(nodeKinds, kind) }

// AuxiliaryNodeKind reports node kinds that exist to anchor dataflow edges and
// are not declarations a reader searches for: locals, closures, type parameters
// and language builtins.
func AuxiliaryNodeKind(kind string) bool { return slices.Contains(auxiliaryNodeKinds, kind) }

var auxiliaryNodeKinds = []string{"local", "closure", "type_parameter", "builtin"}

// AuxiliaryNodeKinds returns the auxiliary kinds for SQL parameters.
func AuxiliaryNodeKinds() []string { return slices.Clone(auxiliaryNodeKinds) }

// FlowKinds returns the wire kinds of flow relationships, for analyses that
// read an edge as "source depends on target" and must skip them.
func FlowKinds() []int16 {
	kinds := []int16{}
	for _, r := range relationships {
		if r.Flow {
			kinds = append(kinds, int16(r.Kind))
		}
	}
	return kinds
}

// NonFlowNames returns the names of every relationship that is not a flow one.
func NonFlowNames() []string {
	names := []string{}
	for _, r := range relationships {
		if !r.Flow {
			names = append(names, r.Name)
		}
	}
	return names
}
