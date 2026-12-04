package graphimport

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// GortexNode is a GraphML node of a Gortex export, reduced to the fields the importer maps.
type GortexNode struct {
	ID, Kind, Name, Language, Prefix, File string
	Start, End                             int
	QualName, Visibility, Signature, Doc   string // search_qual_name, visibility, signature (else search_signature), doc
	TypeFlavor                             string
}

// GortexEdge is a GraphML edge of a Gortex export.
type GortexEdge struct {
	Source, Target, Kind, Origin, File string
	Line                               int
	Confidence                         *float64
	BadConfidence                      bool
}

// GortexExport is the content of a Gortex GraphML export.
type GortexExport struct {
	Nodes []GortexNode
	Edges []GortexEdge
	// BadMeta counts nodes whose node_meta was not a JSON object; their metadata is ignored.
	BadMeta int
}

type gortexDatum struct {
	Key   string `xml:"key,attr"`
	Value string `xml:",chardata"`
}

type gortexXMLNode struct {
	ID   string        `xml:"id,attr"`
	Data []gortexDatum `xml:"data"`
}

type gortexXMLEdge struct {
	Source string        `xml:"source,attr"`
	Target string        `xml:"target,attr"`
	Data   []gortexDatum `xml:"data"`
}

// gortexMeta holds the only node_meta keys the importer reads; encoding/json skips the rest.
type gortexMeta struct {
	Visibility      string `json:"visibility"`
	Signature       string `json:"signature"`
	SearchSignature string `json:"search_signature"`
	SearchQualName  string `json:"search_qual_name"`
	Doc             string `json:"doc"`
	TypeFlavor      string `json:"type_flavor"`
}

// ReadGortex streams a GraphML export written by gortex export --format graphml.
func ReadGortex(r io.Reader) (*GortexExport, error) {
	d := xml.NewDecoder(&quoteRepair{r: bufio.NewReaderSize(r, 64<<10)})
	// Gortex writes a bare & in some ids, such as Markdown headings. The repair leaves & to this lenient
	// decoder: an export from a Gortex version that escapes attributes properly must still read
	// correctly, so the repair may only touch what cannot be valid XML.
	d.Strict = false
	out := &GortexExport{}
	keys := map[string]bool{}
	started, graphSeen := false, false
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read GraphML: %w", err)
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if !started {
			if start.Name.Local != "graphml" {
				return nil, errors.New("not a GraphML document: the root element is not graphml")
			}
			started = true
			continue
		}
		switch start.Name.Local {
		case "key":
			var id, scope string
			for _, a := range start.Attr {
				switch a.Name.Local {
				case "id":
					id = a.Value
				case "for":
					scope = a.Value
				}
			}
			keys[scope+"/"+id] = true
			if err := d.Skip(); err != nil {
				return nil, fmt.Errorf("read GraphML: %w", err)
			}
		case "graph":
			if !keys["node/kind"] || !keys["edge/edge_kind"] {
				return nil, errors.New("not a Gortex export: the GraphML header declares no node kind key or no edge_kind key")
			}
			graphSeen = true
		case "node":
			var n gortexXMLNode
			if err := d.DecodeElement(&n, &start); err != nil {
				return nil, fmt.Errorf("read GraphML: %w", err)
			}
			out.addNode(n)
		case "edge":
			var e gortexXMLEdge
			if err := d.DecodeElement(&e, &start); err != nil {
				return nil, fmt.Errorf("read GraphML: %w", err)
			}
			out.addEdge(e)
		}
	}
	if !started || !graphSeen {
		return nil, errors.New("not a Gortex export: no GraphML graph found")
	}
	return out, nil
}

func (g *GortexExport) addNode(x gortexXMLNode) {
	n := GortexNode{ID: x.ID}
	var meta string
	for _, d := range x.Data {
		switch d.Key {
		case "name":
			n.Name = d.Value
		case "kind":
			n.Kind = d.Value
		case "file_path":
			n.File = d.Value
		case "start_line":
			n.Start, _ = strconv.Atoi(d.Value)
		case "end_line":
			n.End, _ = strconv.Atoi(d.Value)
		case "language":
			n.Language = d.Value
		case "repo_prefix":
			n.Prefix = d.Value
		case "node_meta":
			meta = d.Value
		}
	}
	if meta != "" {
		var m gortexMeta
		if err := json.Unmarshal([]byte(meta), &m); err != nil {
			g.BadMeta++
		} else {
			n.QualName, n.Visibility, n.Doc, n.TypeFlavor = m.SearchQualName, m.Visibility, m.Doc, m.TypeFlavor
			if n.Signature = m.Signature; n.Signature == "" {
				n.Signature = m.SearchSignature
			}
		}
	}
	g.Nodes = append(g.Nodes, n)
}

func (g *GortexExport) addEdge(x gortexXMLEdge) {
	e := GortexEdge{Source: x.Source, Target: x.Target}
	for _, d := range x.Data {
		switch d.Key {
		case "edge_kind":
			e.Kind = d.Value
		case "origin":
			e.Origin = d.Value
		case "edge_file_path":
			e.File = d.Value
		case "edge_line":
			e.Line, _ = strconv.Atoi(d.Value)
		case "confidence":
			if v, err := strconv.ParseFloat(d.Value, 64); err == nil && v >= 0 && v <= 1 {
				e.Confidence = &v
			} else if d.Value != "" {
				e.BadConfidence = true
			}
		}
	}
	g.Edges = append(g.Edges, e)
}

var attrEscaper = strings.NewReplacer(`"`, "&#34;", "<", "&lt;")

// quoteRepair escapes the double quotes and < Gortex leaves raw inside the id, source and target
// attributes of <node> and <edge> start tags (ids such as CMD ["server"]). Those tags are one line;
// every other line passes through untouched.
type quoteRepair struct {
	r       *bufio.Reader
	pending []byte
	err     error
	line    int // number of the line being read, from 1
}

func (q *quoteRepair) Read(p []byte) (int, error) {
	if len(q.pending) == 0 {
		if q.err != nil {
			return 0, q.err
		}
		line, err := q.r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			err = nil // the middle of a long data line, never a start tag
		} else {
			q.line++
		}
		if q.pending, q.err = repairStartTag(line); q.err != nil {
			q.err = fmt.Errorf("line %d: %w", q.line, q.err)
			return 0, q.err
		}
		if err != nil {
			q.err = err
		}
		if len(q.pending) == 0 {
			return 0, q.err
		}
	}
	n := copy(p, q.pending)
	q.pending = q.pending[n:]
	return n, nil
}

func repairStartTag(line []byte) ([]byte, error) {
	trimmed := bytes.TrimLeft(line, " \t")
	indent := line[:len(line)-len(trimmed)]
	body := bytes.TrimRight(trimmed, "\r\n")
	tail := trimmed[len(body):]
	if !bytes.HasSuffix(body, []byte(`">`)) {
		return line, nil
	}
	quote := func(b []byte) []byte { return []byte(attrEscaper.Replace(string(b))) }
	var out []byte
	switch {
	case bytes.HasPrefix(body, []byte(`<node id="`)):
		out = append(out, `<node id="`...)
		out = append(out, quote(body[len(`<node id="`):len(body)-2])...)
	case bytes.HasPrefix(body, []byte(`<edge id="`)):
		srcAt := bytes.Index(body, []byte(`" source="`))
		tgtAt := bytes.LastIndex(body, []byte(`" target="`))
		if bytes.Count(body, []byte(`" source="`)) > 1 || bytes.Count(body, []byte(`" target="`)) > 1 {
			return nil, errors.New(`ambiguous <edge> tag: more than one " source=" or " target=", the ids cannot be told apart`)
		}
		if srcAt < 0 || tgtAt < srcAt {
			return line, nil
		}
		out = append(out, body[:srcAt+len(`" source="`)]...)
		out = append(out, quote(body[srcAt+len(`" source="`):tgtAt])...)
		out = append(out, `" target="`...)
		out = append(out, quote(body[tgtAt+len(`" target="`):len(body)-2])...)
	default:
		return line, nil
	}
	out = append(out, `">`...)
	out = append(out, tail...)
	return append(indent[:len(indent):len(indent)], out...), nil
}
