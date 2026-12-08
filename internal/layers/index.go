package layers

import (
	"context"
	"fmt"
	"maps"
	"sort"

	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Index owns its data. Accessors return copies; indexes may be shared by
// concurrent requests and survive replacement of the current manifest.
type Index struct {
	meta          Metadata
	files         map[string]File
	nodes         map[string]*graph.Node
	edges         map[string][]*graph.Edge
	symbols, refs map[string][]parsecache.Binding
	types         map[graph.NodeType][]string
	tokens        map[string][]string
}

func BuildIndex(ctx context.Context, cache *parsecache.Cache, m Manifest) (*Index, error) {
	i := &Index{meta: m.Metadata, files: map[string]File{}, nodes: map[string]*graph.Node{}, edges: map[string][]*graph.Edge{}, symbols: map[string][]parsecache.Binding{}, refs: map[string][]parsecache.Binding{}, types: map[graph.NodeType][]string{}, tokens: map[string][]string{}}
	paths := make([]string, 0, len(m.Files))
	for p := range m.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		f := m.Files[p]
		i.files[p] = f
		if f.Deleted {
			continue
		}
		e, hit, err := cache.Get(ctx, CacheKey(m.Metadata, p, f))
		if err != nil {
			return nil, err
		}
		if !hit {
			return nil, fmt.Errorf("missing parse artifact: %s", p)
		}
		for _, n := range e.Nodes {
			if n == nil {
				return nil, fmt.Errorf("nil cached node: %s", p)
			}
			if _, exists := i.nodes[n.ID]; exists {
				return nil, fmt.Errorf("duplicate cached node ID %q", n.ID)
			}
			i.nodes[n.ID] = n
			i.types[n.Type] = append(i.types[n.Type], n.ID)
		}
		for _, edge := range e.Edges {
			if edge == nil {
				return nil, fmt.Errorf("nil cached edge: %s", p)
			}
			i.edges[p] = append(i.edges[p], edge)
		}
		for _, s := range e.Symbols {
			i.symbols[s.Name] = append(i.symbols[s.Name], s)
		}
		for _, r := range e.References {
			i.refs[r.Name] = append(i.refs[r.Name], r)
		}
		for id, tokens := range e.Tokens {
			for _, token := range tokens {
				i.tokens[token] = append(i.tokens[token], id)
			}
		}
	}
	for _, ids := range i.tokens {
		sort.Strings(ids)
	}
	return i, nil
}
func (i *Index) Metadata() Metadata { return i.meta }

// Nodes returns independent node values in stable ID order.
func (i *Index) Nodes() []*graph.Node {
	ids := make([]string, 0, len(i.nodes))
	for id := range i.nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*graph.Node, 0, len(ids))
	for _, id := range ids {
		out = append(out, i.Node(id))
	}
	return out
}
func (i *Index) Files() map[string]File        { return maps.Clone(i.files) }
func (i *Index) File(path string) (File, bool) { f, ok := i.files[path]; return f, ok }
func (i *Index) Node(id string) *graph.Node {
	n := i.nodes[id]
	if n == nil {
		return nil
	}
	copy := *n
	copy.Properties = maps.Clone(n.Properties)
	copy.Metrics = maps.Clone(n.Metrics)
	return &copy
}
func (i *Index) ByType(t graph.NodeType) []*graph.Node {
	out := make([]*graph.Node, 0, len(i.types[t]))
	for _, id := range i.types[t] {
		out = append(out, i.Node(id))
	}
	return out
}
func (i *Index) Symbols(name string) []parsecache.Binding {
	return append([]parsecache.Binding(nil), i.symbols[name]...)
}
func (i *Index) References(name string) []parsecache.Binding {
	return append([]parsecache.Binding(nil), i.refs[name]...)
}

// ReferenceBindings returns persisted evidence even when a consumer has
// cleared the corresponding node property after materialising main's edges.
func (i *Index) ReferenceBindings() []parsecache.Binding {
	var out []parsecache.Binding
	for _, bindings := range i.refs {
		out = append(out, bindings...)
	}
	return out
}
func (i *Index) Token(token string) []string { return append([]string(nil), i.tokens[token]...) }
func (i *Index) Edges(path string) []*graph.Edge {
	out := make([]*graph.Edge, 0, len(i.edges[path]))
	for _, e := range i.edges[path] {
		copy := *e
		copy.Properties = maps.Clone(e.Properties)
		out = append(out, &copy)
	}
	return out
}
