package graphimport

import (
	"archive/tar"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/balcsida/graphnest/internal/graphartifact"
	graphv2 "github.com/balcsida/graphnest/internal/graphartifact/v2"
	"google.golang.org/protobuf/proto"
)

var gortexNodeKinds = map[string]string{
	"file": "file", "package": "namespace", "module": "module", "function": "function", "method": "method",
	"closure": "closure", "interface": "interface", "variable": "variable", "constant": "constant",
	"field": "field", "param": "parameter", "local": "local", "import": "import", "enum_member": "enum_member",
	"generic_param": "type_parameter", "builtin": "builtin", "table": "table", "column": "column",
}

// gortexTypeFlavors maps node_meta.type_flavor of a Gortex type node; anything else is a class.
var gortexTypeFlavors = map[string]string{
	"struct": "struct", "class": "class", "interface": "interface", "trait": "trait", "enum": "enum",
	"type_alias": "type_alias", "newtype": "type_alias", "component": "component", "message": "struct", "table": "struct",
}

// gortexRelationships maps a Gortex edge kind to a relationship name; reversed kinds point child -> parent
// or symbol -> annotation in Gortex and are swapped.
var gortexRelationships = map[string]struct {
	name     string
	reversed bool
}{
	"contains": {"contains", false}, "defines": {"contains", false}, "member_of": {"contains", true}, "param_of": {"contains", true},
	"imports": {"imports", false}, "re_exports": {"exports", false}, "references": {"references", false}, "calls": {"calls", false},
	"extends": {"extends", false}, "implements": {"implements", false}, "typed_as": {"type_of", false}, "returns": {"returns", false},
	"instantiates": {"instantiates", false}, "overrides": {"overrides", false}, "annotated": {"decorates", true},
	"reads": {"reads", false}, "writes": {"writes", false}, "captures": {"captures", false}, "throws": {"throws", false},
	"spawns": {"spawns", false}, "sends": {"sends", false}, "recvs": {"receives", false}, "tests": {"tests", false},
	"composes": {"composes", false}, "aliases": {"aliases", false}, "renders_child": {"renders", false}, "queries": {"queries", false},
	"reads_col": {"reads_column", false}, "writes_col": {"writes_column", false},
	"arg_of": {"arg_of", false}, "returns_to": {"returns_to", false}, "value_flow": {"value_flow", false},
}

// GortexOptions configures ConvertGortex.
type GortexOptions struct {
	Repository      string // artifact repository identity
	Commit          string
	Prefix          string // repo_prefix to import; empty when the export has exactly one
	ProducerVersion string
}

// omitted prefixes the Dropped reasons that count an attribute left out of a kept item.
const omitted = "attribute omitted: "

// gortexHashBytes is the length of the hash behind edge and unresolved reference occurrences; a variable so a test can force collisions.
var gortexHashBytes = 12

const maxGortexDoc = 256 << 10 // the documentation limit of graphartifact.ValidateV2

// GortexReport counts what ConvertGortex produced and what it left out.
type GortexReport struct {
	Prefix                          string
	Nodes, Edges, Files, Unresolved int
	NodeKinds, EdgeKinds            map[string]int
	Dropped                         map[string]int // reason -> count
	NotInCommit                     []string       // node paths absent from the commit tree
}

type gortexBlob struct {
	hash string
	size int64
}

// scanGortexTree streams the commit once. wanted maps a path to whether its content must be hashed.
func scanGortexTree(ctx context.Context, git Git, repo, commit string, wanted map[string]bool) (map[string]gortexBlob, error) {
	stream, err := git.Archive(ctx, repo, commit)
	if err != nil {
		return nil, err
	}
	present := map[string]gortexBlob{}
	reader := tar.NewReader(stream)
	for {
		h, err := reader.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				stream.Close()
				return nil, fmt.Errorf("read commit archive: %w", err)
			}
			break
		}
		hashIt, ok := wanted[h.Name]
		if h.Typeflag != tar.TypeReg || !ok {
			continue
		}
		blob := gortexBlob{size: h.Size}
		if hashIt {
			sum := sha256.New()
			if _, err := io.Copy(sum, reader); err != nil {
				stream.Close()
				return nil, fmt.Errorf("read commit archive: %w", err)
			}
			blob.hash = hex.EncodeToString(sum.Sum(nil))
		}
		present[h.Name] = blob
	}
	return present, stream.Close()
}

func gortexHash(n int, parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		io.WriteString(h, p)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:n])
}

func validGortexPath(p string) bool {
	return p != "" && len(p) <= graphartifact.DefaultMaxPathBytes && path.Clean(p) == p && p != "." && p != ".." &&
		!strings.HasPrefix(p, "../") && !strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "\\\x00")
}

func validGortexName(s string) bool {
	return s != "" && len(s) <= graphartifact.DefaultMaxIdentifierBytes
}

const (
	nodeKept = iota + 1
	nodeStub
	nodeOther
	nodeDropped
)

type gortexEntry struct {
	n      *GortexNode
	state  int
	reason string // why a dropped node was dropped
	kind   string // artifact kind
	path   string
	occ    string
}

// Gortex EdgeTierScore (internal/graph/edge.go): the confidence of each provenance tier.
var gortexOriginScore = map[string]float64{"lsp_resolved": 1, "lsp_dispatch": 0.95, "ast_resolved": 0.9, "ast_inferred": 0.7, "text_matched": 0.4}

// gortexTierScore is the same function's answer for an edge with no known origin, by edge kind.
func gortexTierScore(origin, kind string) float64 {
	if s, ok := gortexOriginScore[origin]; ok {
		return s
	}
	switch kind {
	case "value_flow":
		return 0.85
	case "arg_of", "returns_to":
		return 0.7
	}
	return 0.5
}

type gortexEdge struct {
	kind     graphv2.EdgeKind
	name     string // relationship name
	srcFile  bool   // the source node is a file
	src, tgt string
	line     int
	locPath  string
	conf     *float64
	prov     string
}

type gortexRef struct {
	src, name, kind string
	line            int
	locPath, path   string
}

func gortexLocation(line int, locPath string) *graphv2.Location {
	if line < 1 && locPath == "" {
		return nil
	}
	loc := &graphv2.Location{}
	if locPath != "" {
		loc.Path = &locPath
	}
	if line >= 1 {
		loc.Start = &graphv2.Position{Line: proto.Int32(int32(line - 1))}
	}
	return loc
}

// ConvertGortex converts an export to a v2 artifact. It reads the commit's tree once to hash the
// files and to find node paths that are not in it.
func ConvertGortex(ctx context.Context, git Git, repo string, ex *GortexExport, opts GortexOptions) (*graphv2.Artifact, *GortexReport, error) {
	rep := &GortexReport{NodeKinds: map[string]int{}, EdgeKinds: map[string]int{}, Dropped: map[string]int{}, NotInCommit: []string{}}
	drop := func(reason string) { rep.Dropped[reason]++ }
	isStub := func(kind string) bool { return kind == "unresolved" || kind == "external" }

	prefixes := map[string]bool{}
	for _, n := range ex.Nodes {
		if n.Prefix != "" && !isStub(n.Kind) {
			prefixes[n.Prefix] = true
		}
	}
	prefix := opts.Prefix
	switch {
	case prefix == "" && len(prefixes) == 1:
		for p := range prefixes {
			prefix = p
		}
	case prefix == "" && len(prefixes) == 0:
		return nil, nil, errors.New("the export has no node with a repo_prefix")
	case prefix == "" || !prefixes[prefix]:
		return nil, nil, fmt.Errorf("choose a repository with --prefix: the export holds %s", strings.Join(slices.Sorted(maps.Keys(prefixes)), ", "))
	}
	rep.Prefix = prefix
	if ex.BadMeta > 0 {
		rep.Dropped[omitted+"node metadata not a JSON object"] = ex.BadMeta
	}
	omit := func(what string) { rep.Dropped[omitted+what+" too long"]++ }

	// The first of two file nodes with one path wins, so the order must not depend on the export.
	slices.SortStableFunc(ex.Nodes, func(x, y GortexNode) int { return strings.Compare(x.ID, y.ID) })
	ents := make(map[string]*gortexEntry, len(ex.Nodes))
	wanted := map[string]bool{}
	for i := range ex.Nodes {
		n := &ex.Nodes[i]
		if ents[n.ID] != nil {
			return nil, nil, fmt.Errorf("duplicate node id %q in the export", n.ID)
		}
		e := &gortexEntry{n: n}
		ents[n.ID] = e
		switch {
		case isStub(n.Kind):
			e.state = nodeStub
			continue
		case n.Prefix != prefix:
			e.state = nodeOther
			drop("node in other repository prefix")
			continue
		}
		e.state = nodeDropped
		kind, ok := gortexNodeKinds[n.Kind]
		if n.Kind == "type" {
			if kind, ok = gortexTypeFlavors[n.TypeFlavor]; !ok {
				kind, ok = "class", true
			}
		}
		if !ok {
			e.reason = "node kind " + n.Kind
		} else if n.ID == "" || len(n.ID) > graphartifact.DefaultMaxIdentifierBytes {
			e.reason = "node id not representable"
		} else if len(n.Name) > graphartifact.DefaultMaxIdentifierBytes {
			e.reason = "node name too long"
		} else {
			rel := n.File
			if rel != "" {
				rel = strings.TrimPrefix(rel, prefix+"/")
			}
			if (rel != "" || kind == "file") && !validGortexPath(rel) {
				e.reason = "node path not representable"
			} else {
				e.kind, e.path, e.state = kind, rel, nodeKept
				if rel != "" {
					wanted[rel] = wanted[rel] || kind == "file"
				}
			}
		}
		if e.state == nodeDropped {
			drop(e.reason)
		}
	}

	present, err := scanGortexTree(ctx, git, repo, opts.Commit, wanted)
	if err != nil {
		return nil, nil, err
	}

	a := &graphv2.Artifact{SchemaVersion: 2, Repository: opts.Repository, Commit: opts.Commit,
		Producer: &graphv2.Producer{Name: "gortex", Version: opts.ProducerVersion, Configuration: "graphml"}}
	occs := map[string]string{}
	missing := map[string]bool{}
	filed := map[string]bool{}
	for i := range ex.Nodes {
		e := ents[ex.Nodes[i].ID]
		if e.state != nodeKept {
			continue
		}
		n := e.n
		blob, ok := present[e.path]
		if e.path != "" && !ok {
			e.state, e.reason = nodeDropped, "node not in commit"
			drop(e.reason)
			missing[e.path] = true
			continue
		}
		if e.kind == "file" {
			if filed[e.path] {
				e.state, e.reason = nodeDropped, "file node with a repeated path"
				drop(e.reason)
				continue
			}
			filed[e.path] = true
		}
		e.occ = gortexHash(12, "graphnest.gortex.node", n.ID)
		if other, dup := occs[e.occ]; dup {
			return nil, nil, fmt.Errorf("node occurrence collision between %q and %q", other, n.ID)
		}
		occs[e.occ] = n.ID
		fit := func(what, v string, limit int) string {
			if len(v) > limit {
				omit("node " + what)
				return ""
			}
			return v
		}
		const idMax = graphartifact.DefaultMaxIdentifierBytes
		n.QualName, n.Language = fit("qualified name", n.QualName, idMax), fit("language", n.Language, idMax)
		n.Signature, n.Visibility, n.Doc = fit("signature", n.Signature, idMax), fit("visibility", n.Visibility, idMax), fit("documentation", n.Doc, maxGortexDoc)
		node := &graphv2.Node{SourceId: n.ID, Occurrence: e.occ, Kind: e.kind, Name: n.Name, QualifiedName: n.QualName, Language: n.Language}
		if e.path != "" {
			node.Path = proto.String(e.path)
		}
		if n.Start >= 1 {
			node.Location = &graphv2.Location{Start: &graphv2.Position{Line: proto.Int32(int32(n.Start - 1))}}
			if n.End >= n.Start {
				node.Location.End = &graphv2.Position{Line: proto.Int32(int32(n.End - 1))}
			}
		}
		for _, f := range []struct {
			dst **string
			v   string
		}{{&node.Documentation, n.Doc}, {&node.Signature, n.Signature}, {&node.Visibility, n.Visibility}} {
			if f.v != "" {
				*f.dst = proto.String(f.v)
			}
		}
		a.Nodes = append(a.Nodes, node)
		rep.NodeKinds[e.kind]++
		if e.kind == "file" {
			a.Files = append(a.Files, &graphv2.File{Path: e.path, ContentHash: blob.hash, Size: blob.size, Language: n.Language})
		}
	}
	rep.NotInCommit = slices.Sorted(maps.Keys(missing))
	slices.SortFunc(a.Nodes, func(x, y *graphv2.Node) int { return strings.Compare(x.SourceId, y.SourceId) })
	slices.SortFunc(a.Files, func(x, y *graphv2.File) int { return strings.Compare(x.Path, y.Path) })

	var edges []gortexEdge
	var refs []gortexRef
	for i := range ex.Edges {
		e := &ex.Edges[i]
		if e.Origin == "speculative" {
			drop("edge origin speculative")
			continue
		}
		r, ok := gortexRelationships[e.Kind]
		if !ok {
			drop("edge kind " + e.Kind)
			continue
		}
		s, t := ents[e.Source], ents[e.Target]
		switch {
		case s == nil || t == nil:
			drop("edge endpoint missing from the export")
			continue
		case s.state == nodeOther || t.state == nodeOther:
			drop("edge in other repository prefix")
			continue
		}
		if e.BadConfidence {
			drop(omitted + "edge confidence not representable")
		}
		locPath := strings.TrimPrefix(e.File, prefix+"/")
		if locPath != "" && !validGortexPath(locPath) {
			drop(omitted + "edge path not representable")
			locPath = ""
		}
		if t.state == nodeStub {
			switch {
			case s.state == nodeStub:
				drop("unresolved reference from an unresolved or external node")
			case s.state != nodeKept:
				drop("unresolved reference from a dropped node")
			case r.reversed:
				drop("unresolved reference with a reversed kind")
			case !validGortexName(t.n.Name):
				drop("unresolved reference with an invalid name")
			default:
				ref := gortexRef{src: s.occ, name: t.n.Name, kind: r.name, line: e.Line, path: locPath}
				if locPath != s.path {
					ref.locPath = locPath
				}
				refs = append(refs, ref)
			}
			continue
		}
		switch {
		case s.state == nodeStub:
			drop("edge from an unresolved or external node")
			continue
		case s.state != nodeKept:
			drop("edge endpoint dropped: " + s.reason)
			continue
		case t.state != nodeKept:
			drop("edge endpoint dropped: " + t.reason)
			continue
		}
		if r.reversed {
			s, t = t, s
		}
		rel, _ := graphartifact.ParseRelationship(r.name)
		edge := gortexEdge{kind: rel.WireKind(), name: r.name, srcFile: s.n.Kind == "file", src: s.occ, tgt: t.occ, line: e.Line, conf: e.Confidence, prov: e.Origin}
		// Structure is certain by construction; a min_confidence filter must not cut it.
		if edge.conf == nil && r.name != "contains" && r.name != "imports" {
			score := gortexTierScore(e.Origin, e.Kind)
			edge.conf = &score
		}
		if len(edge.prov) > graphartifact.DefaultMaxIdentifierBytes {
			omit("edge origin")
			edge.prov = ""
		}
		if locPath != s.path {
			edge.locPath = locPath
		}
		edges = append(edges, edge)
	}

	slices.SortFunc(edges, func(x, y gortexEdge) int {
		return cmp.Or(cmp.Compare(x.kind, y.kind), strings.Compare(x.src, y.src), strings.Compare(x.tgt, y.tgt), cmp.Compare(x.line, y.line),
			strings.Compare(x.locPath, y.locPath), strings.Compare(x.prov, y.prov), cmp.Compare(confidenceOrder(x.conf), confidenceOrder(y.conf)))
	})
	// Containment is a tree: one parent per node, and a repeated pair is one edge. The edges are
	// sorted, so the first of a pair has the smallest line.
	type parent struct {
		file bool
		src  string
	}
	parents := map[string]parent{}
	for _, e := range edges {
		if p, seen := parents[e.tgt]; e.name == "contains" && (!seen || cmp.Or(compareBool(e.srcFile, p.file), strings.Compare(e.src, p.src)) < 0) {
			parents[e.tgt] = parent{e.srcFile, e.src}
		}
	}
	ordinals := map[string]int{}
	kept := map[[2]string]bool{}
	for _, e := range edges {
		if e.name == "contains" {
			switch p := parents[e.tgt]; {
			case p.src != e.src && e.srcFile:
				drop("contains from a file skipped: the member has a member_of or param_of parent")
				continue
			case p.src != e.src:
				drop("contains skipped: the node has another parent")
				continue
			case kept[[2]string{e.src, e.tgt}]:
				drop("contains repeated: collapsed into one edge")
				continue
			}
			kept[[2]string{e.src, e.tgt}] = true
		}
		rep.EdgeKinds[e.name]++
		out := &graphv2.Edge{Occurrence: gortexOccurrence(ordinals, "edge", strconv.Itoa(int(e.kind)), e.src, e.tgt, strconv.Itoa(e.line)),
			Source: e.src, Target: e.tgt, Kind: e.kind, Location: gortexLocation(e.line, e.locPath), Confidence: e.conf}
		if e.prov != "" {
			out.Provenance = proto.String(e.prov)
		}
		a.Edges = append(a.Edges, out)
	}

	slices.SortFunc(refs, func(x, y gortexRef) int {
		return cmp.Or(strings.Compare(x.kind, y.kind), strings.Compare(x.src, y.src), strings.Compare(x.name, y.name), cmp.Compare(x.line, y.line), strings.Compare(x.path, y.path))
	})
	ordinals = map[string]int{}
	for _, r := range refs {
		out := &graphv2.UnresolvedReference{Occurrence: gortexOccurrence(ordinals, "unresolved", r.kind, r.src, r.name, strconv.Itoa(r.line)),
			Source: r.src, Name: r.name, Kind: r.kind, Location: gortexLocation(r.line, r.locPath)}
		if r.path != "" {
			out.Path = proto.String(r.path)
		}
		a.Unresolved = append(a.Unresolved, out)
	}
	rep.Nodes, rep.Edges, rep.Files, rep.Unresolved = len(a.Nodes), len(a.Edges), len(a.Files), len(a.Unresolved)
	return a, rep, nil
}

// gortexOccurrence hashes a fact; facts whose short hash is the same get distinct ordinals in their sorted order.
func gortexOccurrence(ordinals map[string]int, parts ...string) string {
	id := gortexHash(gortexHashBytes, parts...)
	ordinals[id]++
	return id + ":" + strconv.Itoa(ordinals[id]-1)
}

func compareBool(x, y bool) int {
	switch {
	case x == y:
		return 0
	case y:
		return -1
	}
	return 1
}

func confidenceOrder(c *float64) float64 {
	if c == nil {
		return -1
	}
	return *c
}
