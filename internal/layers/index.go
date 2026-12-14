package layers

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

// Index owns its data. Accessors return copies; indexes may be shared by
// concurrent requests and survive replacement of the current manifest.
type Index struct {
	meta          Metadata
	files         map[string]File
	nodes         map[string]*graph.Node
	sources       map[string][]string
	fileNodes     map[string][]*graph.Node
	edges         map[string][]*graph.Edge
	implements    map[string][]*graph.Edge
	symbols, refs map[string][]parsecache.Binding
	fileRefs      map[string][]parsecache.Binding
	types         map[graph.NodeType][]string
	tokens        map[string][]string
	lookup        map[string]map[string][]string
	lookupTerms   map[string][]string
}

func BuildIndex(ctx context.Context, cache *parsecache.Cache, m Manifest) (*Index, error) {
	if observe, ok := ctx.Value(indexBuildObserverKey{}).(func(string)); ok {
		observe(m.Scope)
	}
	i := &Index{
		meta:       m.Metadata,
		files:      map[string]File{},
		nodes:      map[string]*graph.Node{},
		sources:    map[string][]string{},
		fileNodes:  map[string][]*graph.Node{},
		edges:      map[string][]*graph.Edge{},
		implements: map[string][]*graph.Edge{},
		symbols:    map[string][]parsecache.Binding{},
		refs:       map[string][]parsecache.Binding{},
		fileRefs:   map[string][]parsecache.Binding{},
		types:      map[graph.NodeType][]string{},
		tokens:     map[string][]string{},
	}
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
			i.fileNodes[p] = append(i.fileNodes[p], n)
			i.sources[n.ID] = append(i.sources[n.ID], p)
			if old, exists := i.nodes[n.ID]; exists {
				if old.Type != n.Type || old.Name != n.Name || old.QualifiedName != n.QualifiedName || (!SharedType(n.Type) && old.FilePath != n.FilePath) {
					return nil, fmt.Errorf("conflicting cached node ID %q in %s", n.ID, p)
				}
				// Sorted source paths choose the canonical value independently
				// of map iteration. Every contributor remains available below.
				continue
			}
			i.nodes[n.ID] = n
			i.types[n.Type] = append(i.types[n.Type], n.ID)
		}
		for _, edge := range e.Edges {
			if edge == nil {
				return nil, fmt.Errorf("nil cached edge: %s", p)
			}
			i.edges[p] = append(i.edges[p], edge)
			if edge.Type == graph.EdgeImplements {
				i.implements[edge.TargetID] = append(i.implements[edge.TargetID], edge)
			}
		}
		for _, s := range e.Symbols {
			i.symbols[s.Name] = append(i.symbols[s.Name], s)
		}
		for _, r := range e.References {
			i.refs[r.Name] = append(i.refs[r.Name], r)
			i.fileRefs[r.FilePath] = append(i.fileRefs[r.FilePath], r)
		}
		for id, tokens := range e.Tokens {
			for _, token := range tokens {
				i.tokens[token] = append(i.tokens[token], id)
			}
		}
	}
	for token, ids := range i.tokens {
		sort.Strings(ids)
		i.tokens[token] = slices.Compact(ids)
	}
	i.lookup = map[string]map[string][]string{}
	for _, fileNodes := range i.fileNodes {
		for _, n := range fileNodes {
			id := n.ID
			all := LookupValues(n)
			for kind, values := range SearchLookupValues(n) {
				all[kind] = values
			}
			for kind, values := range all {
				if i.lookup[kind] == nil {
					i.lookup[kind] = map[string][]string{}
				}
				for _, value := range values {
					i.lookup[kind][value] = append(i.lookup[kind][value], id)
				}
			}
		}
	}
	i.lookupTerms = map[string][]string{}
	for kind, values := range i.lookup {
		for value := range values {
			i.lookupTerms[kind] = append(i.lookupTerms[kind], value)
		}
		sort.Strings(i.lookupTerms[kind])
	}
	return i, nil
}

type indexBuildObserverKey struct{}

// WithIndexBuildObserver counts cold builds separately from request lookups.
func WithIndexBuildObserver(ctx context.Context, observe func(string)) context.Context {
	return context.WithValue(ctx, indexBuildObserverKey{}, observe)
}

// LookupValues is shared by persisted and manifest indexes so both select the
// same candidates. Directory ancestors support bounded prefix queries.
func LookupValues(n *graph.Node) map[string][]string {
	values := map[string][]string{"name": {n.Name}, "qualified": {n.QualifiedName}, "file": {n.FilePath}, "package": {n.Package}, "type": {string(n.Type)}}
	if n.Type == graph.NodePackage {
		values["package-group"] = []string{PackageGroupValue(filepath.Dir(n.FilePath), n.Name)}
	}
	values["word"] = kitsearch.Tokenize(n.Name)
	if n.Type == graph.NodeAPIEndpoint {
		values["endpoint-path"] = []string{n.Properties["path"]}
	}
	for _, prop := range []string{"unresolved_calls", "implements", "bases", "extends"} {
		for _, part := range strings.Split(n.Properties[prop], ",") {
			if part = strings.TrimSpace(part); part != "" {
				values["reference"] = append(values["reference"], part)
			}
		}
	}
	if n.Type == graph.NodeDependency {
		values["reference"] = append(values["reference"], n.Name, n.Properties["path"])
	}
	if kind, ok := n.Properties["kind"]; ok {
		values["kind"] = []string{kind}
	}
	if n.FilePath != "" {
		dir := filepath.ToSlash(filepath.Dir(n.FilePath))
		values["directory"] = []string{dir}
		values["directory-name"] = []string{filepath.Base(dir)}
		for {
			values["under"] = append(values["under"], dir)
			next := filepath.ToSlash(filepath.Dir(dir))
			if next == dir {
				break
			}
			dir = next
		}
	}
	return values
}

// PackageGroupValue distinguishes same-named packages in different folders.
func PackageGroupValue(directory, name string) string {
	data, _ := json.Marshal([]string{filepath.ToSlash(filepath.Clean(directory)), name})
	return string(data)
}

// Lookup copies only indexed candidates, in stable ID order. match selects
// vocabulary entries (not nodes), e.g. wildcard names or keyword prefixes.
func (i *Index) Lookup(kind, value string, match func(string) bool) []*graph.Node {
	seen := map[string]bool{}
	if match == nil {
		for _, id := range i.lookup[kind][value] {
			seen[id] = true
		}
	} else if kind == "where-word" {
		terms := i.lookupTerms[kind]
		start := sort.SearchStrings(terms, value)
		for _, word := range terms[start:] {
			if !strings.HasPrefix(word, value) {
				break
			}
			if match(word) {
				for _, id := range i.lookup[kind][word] {
					seen[id] = true
				}
			}
		}
	} else {
		for word, ids := range i.lookup[kind] {
			if match(word) {
				for _, id := range ids {
					seen[id] = true
				}
			}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*graph.Node, 0, len(ids))
	for _, id := range ids {
		out = append(out, i.Node(id))
	}
	return out
}

func LookupFilter(f graph.NodeFilter) (kind, value string, match func(string) bool) {
	switch {
	case f.FilePath != "":
		return "file", f.FilePath, nil
	case f.NamePattern != "":
		if !strings.ContainsAny(f.NamePattern, "*?[\\") {
			return "name", f.NamePattern, nil
		}
		return "name", f.NamePattern, func(s string) bool { ok, _ := filepath.Match(f.NamePattern, s); return ok }
	case f.Package != "":
		return "package", f.Package, nil
	case f.Type != "":
		return "type", string(f.Type), nil
	case f.Properties["kind"] != "":
		return "kind", f.Properties["kind"], func(s string) bool { return strings.Contains(s, f.Properties["kind"]) }
	}
	return "", "", nil
}

// SharedType identifies structural entities a parser may emit for several
// source files. A package/service with its own source path remains file-owned.
func SharedType(t graph.NodeType) bool {
	switch t {
	case graph.NodeDirectory, graph.NodePackage, graph.NodeYear, graph.NodeMonth, graph.NodeDate, graph.NodeTopic, graph.NodeService:
		return true
	}
	return false
}

func (i *Index) Shared(id string) bool {
	n := i.nodes[id]
	sources := i.sources[id]
	return n != nil && len(sources) > 0 && (len(sources) > 1 || (SharedType(n.Type) && n.FilePath != sources[0]))
}

func (i *Index) Sources(id string) []string { return slices.Clone(i.sources[id]) }

// FileNodes includes structural contributors whose own FilePath is a
// directory or empty. They must not disappear when publishing main's files.
func (i *Index) FileNodes(path string) []*graph.Node {
	return i.FileNodesMatching(path, nil)
}

// FileNodesMatching copies only selected IDs. Publication uses this to retain
// structural contributions without cloning every file-owned property map.
func (i *Index) FileNodesMatching(path string, include func(string) bool) []*graph.Node {
	var out []*graph.Node
	for _, n := range i.fileNodes[path] {
		if include != nil && !include(n.ID) {
			continue
		}
		copy := *n
		copy.Properties = maps.Clone(n.Properties)
		copy.Metrics = maps.Clone(n.Metrics)
		out = append(out, &copy)
	}
	return out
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

// FileReferences returns persisted reference bindings emitted for a single file.
func (i *Index) FileReferences(path string) []parsecache.Binding {
	return append([]parsecache.Binding(nil), i.fileRefs[path]...)
}

// Implements returns parser-local Implements edges targeting targetID.
func (i *Index) Implements(targetID string) []*graph.Edge {
	out := make([]*graph.Edge, 0, len(i.implements[targetID]))
	for _, e := range i.implements[targetID] {
		copy := *e
		copy.Properties = maps.Clone(e.Properties)
		out = append(out, &copy)
	}
	return out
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
	return i.EdgesMatching(path, nil)
}

// EdgesMatching selects by endpoint IDs before copying edge properties.
func (i *Index) EdgesMatching(path string, include func(string, string) bool) []*graph.Edge {
	out := make([]*graph.Edge, 0, len(i.edges[path]))
	for _, e := range i.edges[path] {
		if include != nil && !include(e.SourceID, e.TargetID) {
			continue
		}
		copy := *e
		copy.Properties = maps.Clone(e.Properties)
		out = append(out, &copy)
	}
	return out
}
