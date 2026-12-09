package codeverbs

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/answer"
	"github.com/imyousuf/CodeEagle/internal/layers/cards"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type Request struct {
	Target string   `json:"target,omitempty"`
	Names  []string `json:"names,omitempty"`
	In     string   `json:"in,omitempty"`
	Body   bool     `json:"body,omitempty"`
	JSON   bool     `json:"json,omitempty"`
	Fresh  bool     `json:"fresh,omitempty"`
	Budget int      `json:"budget,omitempty"`
	Limit  int      `json:"limit,omitempty"`
}
type SourceLine struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}
type Definition struct {
	Node          *graph.Node  `json:"node"`
	Doc           string       `json:"doc,omitempty"`
	Body          []SourceLine `json:"body,omitempty"`
	BodyTruncated bool         `json:"body_truncated,omitempty"`
	BodyOmitted   int          `json:"body_omitted,omitempty"`
	SourceError   string       `json:"source_error,omitempty"`
}
type Section struct {
	Name      string             `json:"name"`
	Total     int                `json:"total"`
	Hits      []search.SymbolHit `json:"hits"`
	Truncated bool               `json:"truncated,omitempty"`
}
type Package struct {
	Node     *graph.Node       `json:"node"`
	Card     cards.PackageCard `json:"package_card"`
	Summary  string            `json:"summary,omitempty"`
	Stale    bool              `json:"stale"`
	Computed bool              `json:"computed,omitempty"`
}
type Result struct {
	Roots             []string `json:"roots,omitempty"`
	Method            string   `json:"method"`
	View              string   `json:"view"`
	Generation        uint64   `json:"generation"`
	PendingEmbeddings int      `json:"pending_embeddings"`
	Entries           []Entry  `json:"entries"`
}
type Entry struct {
	Target      string       `json:"target"`
	Files       []string     `json:"files"`
	Total       int          `json:"total"`
	Omitted     int          `json:"omitted,omitempty"`
	Definitions []Definition `json:"definitions,omitempty"`
	Sections    []Section    `json:"sections,omitempty"`
	Packages    []Package    `json:"packages,omitempty"`
	Truncated   bool         `json:"truncated,omitempty"`
}

func nodeFiles(nodes []*graph.Node) []string {
	seen := map[string]bool{}
	var files []string
	for _, n := range nodes {
		if n.FilePath != "" && !seen[n.FilePath] {
			seen[n.FilePath] = true
			files = append(files, n.FilePath)
		}
	}
	sort.Strings(files)
	return files
}

type viewKey struct{}

// View is the caller's repository view. Vectors is optional: the daemon
// attaches its already-open index here, in process, with no protocol field.
// A nil Vectors means the verb searches by keywords only.
type View struct {
	Roots   []string
	Branch  string
	Vectors search.VectorSearcher
}

func WithView(ctx context.Context, roots []string, branch string) context.Context {
	view, _ := ctx.Value(viewKey{}).(View)
	view.Roots = roots
	view.Branch = branch
	return context.WithValue(ctx, viewKey{}, view)
}

// WithVectors attaches an optional vector index to the view already on ctx.
// Nil clears it. The daemon protocol is unchanged.
func WithVectors(ctx context.Context, vs search.VectorSearcher) context.Context {
	view, _ := ctx.Value(viewKey{}).(View)
	view.Vectors = vs
	return context.WithValue(ctx, viewKey{}, view)
}

// Vectors is the index on the view context, or nil when this call has none.
func Vectors(ctx context.Context) search.VectorSearcher {
	view, _ := ctx.Value(viewKey{}).(View)
	return view.Vectors
}
func decode(b json.RawMessage) (Request, error) {
	var r Request
	if e := json.Unmarshal(b, &r); e != nil {
		return r, e
	}
	r.Names = answer.SplitNames(append(r.Names, r.Target))
	if len(r.Names) == 0 {
		return r, fmt.Errorf("target is required")
	}
	if r.Limit == 0 {
		r.Limit = 100
	}
	if r.Limit < 1 || r.Limit > 1000 {
		return r, fmt.Errorf("limit must be 1..1000")
	}
	if r.Budget < 0 {
		return r, fmt.Errorf("budget cannot be negative")
	}
	return r, nil
}

type operation func(context.Context, graph.Store, []*graph.Node, Request, string) (Entry, error)

func handler(method string, op operation) Handler {
	return func(ctx context.Context, s graph.Store, b json.RawMessage) (json.RawMessage, error) {
		r, e := decode(b)
		if e != nil {
			return nil, e
		}
		nodes, e := s.QueryNodes(ctx, graph.NodeFilter{})
		if e != nil {
			return nil, e
		}
		sortNodes(nodes)
		view, _ := ctx.Value(viewKey{}).(View)
		result := Result{Method: method, Entries: []Entry{}, Roots: view.Roots}
		for _, name := range r.Names {
			entry, e := op(ctx, s, nodes, r, name)
			if e != nil {
				return nil, e
			}
			result.Entries = append(result.Entries, entry)
		}
		return json.Marshal(result)
	}
}
func sortNodes(ns []*graph.Node) {
	sort.SliceStable(ns, func(i, j int) bool {
		a, b := ns[i], ns[j]
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.ID < b.ID
	})
}
func under(path, dir string) bool {
	path = filepath.ToSlash(filepath.Clean(path))
	dir = filepath.ToSlash(filepath.Clean(dir))
	return dir == "." || path == dir || strings.HasPrefix(path, dir+"/")
}
func definitions(nodes []*graph.Node, name, in string) []*graph.Node {
	var out []*graph.Node
	for _, n := range nodes {
		if !symbol(n) {
			continue
		}
		if (n.ID == name || n.Name == name || n.QualifiedName == name) && (in == "" || under(n.FilePath, in)) {
			out = append(out, n)
		}
	}
	return out
}
func symbol(n *graph.Node) bool {
	switch n.Type {
	case graph.NodeFunction, graph.NodeMethod, graph.NodeStruct, graph.NodeClass, graph.NodeInterface, graph.NodeEnum, graph.NodeType_, graph.NodeVariable, graph.NodeConstant, graph.NodeTestFunction:
		return true
	}
	return false
}
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}
func hit(n *graph.Node) search.SymbolHit {
	return search.SymbolHit{ID: n.ID, Name: n.Name, QualifiedName: n.QualifiedName, Type: n.Type, FilePath: n.FilePath, Line: n.Line, Text: n.Signature, Resolved: true}
}
func section(name string, hits []search.SymbolHit, limit int) Section {
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.ID < b.ID
	})
	s := Section{Name: name, Total: len(hits), Hits: hits}
	if len(hits) > limit {
		s.Truncated = true
		s.Hits = hits[:limit]
	}
	return s
}
