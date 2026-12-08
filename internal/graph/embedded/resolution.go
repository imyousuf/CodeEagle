package embedded

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	daemonlayers "github.com/imyousuf/CodeEagle/internal/daemon/layers"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"sort"
	"strings"
)

// resolutionView supplies indexed candidates to the shared linker. It never
// calls GetEdges, which would recursively enter read-time resolution.
type resolutionView struct {
	graph.Store
	view    *maskedView
	files   map[string][]*graph.Node
	symbols map[string][]FileIndexEntry
	refs    map[string][]FileIndexEntry
}

func (v *maskedView) resolverView() *resolutionView {
	r := &resolutionView{Store: v.store, view: v, files: map[string][]*graph.Node{}, symbols: map[string][]FileIndexEntry{}, refs: map[string][]FileIndexEntry{}}
	for rank, scope := range v.scopes {
		if scope.index == nil {
			continue
		}
		for path := range scope.index.Files() {
			if v.visible(path, rank) {
				r.files[path] = nil
			}
		}
		for _, n := range scope.index.Nodes() {
			if n.FilePath == "" || !v.visible(n.FilePath, rank) {
				continue
			}
			v.tag(n, scope.name)
			r.files[n.FilePath] = append(r.files[n.FilePath], n)
			refs, syms := nodeEntries(n)
			r.refs[n.FilePath] = append(r.refs[n.FilePath], refs...)
			for _, e := range syms {
				r.symbols[e.Name] = append(r.symbols[e.Name], e)
			}
		}
		for _, ref := range scope.index.ReferenceBindings() {
			if v.visible(ref.FilePath, rank) {
				r.refs[ref.FilePath] = append(r.refs[ref.FilePath], FileIndexEntry{Name: ref.Name, FilePath: ref.FilePath, NodeID: ref.NodeID, Kind: ref.Kind})
			}
		}
	}
	return r
}
func (r *resolutionView) GetNode(ctx context.Context, id string) (*graph.Node, error) {
	return r.view.node(ctx, id)
}
func (r *resolutionView) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	var out []*graph.Node
	seen := map[string]bool{}
	add := func(n *graph.Node) {
		if !seen[n.ID] {
			seen[n.ID] = true
			if graph.Matches(n, f) {
				out = append(out, n)
			}
		}
	}
	if f.FilePath != "" {
		if ns, ok := r.files[f.FilePath]; ok {
			for _, n := range ns {
				add(n)
			}
			return out, nil
		}
	} else {
		for _, ns := range r.files {
			for _, n := range ns {
				add(n)
			}
		}
	}
	for rank, scope := range r.view.scopes {
		if scope.index != nil {
			continue
		}
		ns, err := r.view.store.PhysicalView(scope.name, []string{scope.name}).QueryNodes(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, n := range ns {
			if r.view.visible(n.FilePath, rank) {
				add(n)
			}
		}
	}
	return out, nil
}
func (r *resolutionView) entries(ctx context.Context, family, direction, value string) ([]FileIndexEntry, error) {
	var out []FileIndexEntry
	err := r.view.store.read(ctx, func(txn *badger.Txn) error {
		for rank, scope := range r.view.scopes {
			if scope.index != nil {
				continue
			}
			if err := visitEntries(txn, fileIndexKey(family, scope.name, direction, value), func(e FileIndexEntry) error {
				if r.view.visible(e.FilePath, rank) {
					out = append(out, e)
				}
				return ctx.Err()
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}
func (r *resolutionView) FileReferences(ctx context.Context, path string) ([]FileIndexEntry, error) {
	if _, ok := r.files[path]; ok {
		return r.refs[path], nil
	}
	return r.entries(ctx, prefixRef, "file", path)
}
func (r *resolutionView) SymbolsNamed(ctx context.Context, name string) ([]FileIndexEntry, error) {
	es, err := r.entries(ctx, prefixSym, "name", name)
	return append(append([]FileIndexEntry(nil), r.symbols[name]...), es...), err
}
func (v *maskedView) resolvedEdges(ctx context.Context) (*daemonlayers.Edges, error) {
	var key strings.Builder
	if v.store.physical {
		// A retired physical scope has no projected layer edges, even when
		// an ordinary view of the same scope/generation has cached them.
		key.WriteString("physical\x00")
	} else {
		key.WriteString("view\x00")
	}
	err := v.store.read(ctx, func(txn *badger.Txn) error {
		for _, scope := range v.scopes {
			g, err := readGeneration(txn, scope.name)
			if err != nil {
				return err
			}
			fmt.Fprintf(&key, "%s\x00%d\x00", scope.name, g)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return v.runtime.edges.Get(ctx, key.String(), func() (*daemonlayers.Edges, error) {
		r := v.resolverView()
		sources := map[string]bool{}
		for p := range r.files {
			sources[p] = true
		}
		for name := range r.symbols {
			refs, err := r.entries(ctx, prefixRef, "name", name)
			if err != nil {
				return nil, err
			}
			for _, ref := range refs {
				sources[ref.FilePath] = true
			}
		}
		paths := make([]string, 0, len(sources))
		for p := range sources {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		resolver, err := linker.NewResolver(ctx, r)
		if err != nil {
			return nil, err
		}
		edges, err := resolver.ResolveFiles(ctx, paths)
		if err != nil {
			return nil, err
		}
		// Parser-local edges share the same generation cache and endpoint checks.
		for rank, scope := range v.scopes {
			if scope.index == nil {
				continue
			}
			for path := range scope.index.Files() {
				if !v.visible(path, rank) {
					continue
				}
				for _, e := range scope.index.Edges(path) {
					if e.Properties == nil {
						e.Properties = map[string]string{}
					}
					e.Properties[PropOwnerPath] = path
					edges = append(edges, e)
				}
			}
		}
		var valid []*graph.Edge
		seen := map[string]bool{}
		for _, e := range edges {
			if seen[e.ID] {
				continue
			}
			src, err := v.node(ctx, e.SourceID)
			if err != nil {
				continue
			}
			if _, err := v.node(ctx, e.TargetID); err != nil {
				continue
			}
			scope := src.Properties["graph_source"]
			if rank, ok := v.owners[e.Properties[PropOwnerPath]]; ok {
				scope = v.scopes[rank].name
			}
			tagEdgeSource(e, scope)
			seen[e.ID] = true
			valid = append(valid, e)
		}
		return daemonlayers.NewEdges(valid, sources), nil
	})
}
