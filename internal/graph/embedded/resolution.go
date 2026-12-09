package embedded

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	daemonlayers "github.com/imyousuf/CodeEagle/internal/daemon/layers"
	"github.com/imyousuf/CodeEagle/internal/layers"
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

// ResolutionCacheStats exposes bounded-cache diagnostics without graph reads.
func (s *BranchStore) ResolutionCacheStats() daemonlayers.EdgeCacheStats {
	if s.layerRuntime == nil {
		return daemonlayers.EdgeCacheStats{}
	}
	return s.layerRuntime.edges.Stats()
}

// MaterializedReadView removes empty overlay scopes from an unchanged view.
// Main already owns its resolved edges; empty worktree layers must not create
// a new resolution cache or add failed per-node lookups to every caller read.
// Any changed/deleted/pinned file prevents this shortcut.
func (s *BranchStore) MaterializedReadView(ctx context.Context) (*BranchStore, error) {
	v, err := s.layerView(ctx)
	if err != nil || v == nil || len(v.owners) != 0 {
		return s, err
	}
	var reads []string
	for _, scope := range v.scopes {
		if scope.index == nil {
			reads = append(reads, scope.name)
		}
	}
	if len(reads) == 0 {
		return s, nil
	}
	return s.View(s.writeBranch, reads), nil
}

// GoImplementors reads parser/materialized Implements evidence without entering
// resolvedEdges recursively. Visibility is checked against the same snapshot.
func (r *resolutionView) GoImplementors(ctx context.Context, id string) ([]*graph.Node, error) {
	seen := map[string]bool{}
	var out []*graph.Node
	add := func(edge *graph.Edge, scope string) error {
		if edge.Type != graph.EdgeImplements || edge.TargetID != id || seen[edge.SourceID] {
			return nil
		}
		n, e := r.view.node(ctx, edge.SourceID)
		if e != nil {
			return nil
		}
		if n.Properties[graph.PropGraphSource] != scope {
			return nil
		}
		seen[n.ID] = true
		out = append(out, n)
		return nil
	}
	for rank, scope := range r.view.scopes {
		if scope.index != nil {
			for file := range scope.index.Files() {
				if !r.view.visible(file, rank) {
					continue
				}
				for _, edge := range scope.index.Edges(file) {
					if e := add(edge, scope.name); e != nil {
						return nil, e
					}
				}
			}
		} else {
			es, e := r.view.store.PhysicalView(scope.name, []string{scope.name}).GetEdges(ctx, id, graph.EdgeImplements)
			if e != nil {
				return nil, e
			}
			for _, edge := range es {
				if e = add(edge, scope.name); e != nil {
					return nil, e
				}
			}
		}
	}
	return out, nil
}

func (s *BranchStore) GoImplementors(ctx context.Context, id string) ([]*graph.Node, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	view, e := s.layerView(ctx)
	if e != nil {
		return nil, e
	}
	if view != nil {
		return view.resolverView().GoImplementors(ctx, id)
	}
	seen := map[string]bool{}
	var out []*graph.Node
	for _, scope := range s.readBranches {
		es, e := s.PhysicalView(scope, []string{scope}).GetEdges(ctx, id, graph.EdgeImplements)
		if e != nil {
			return nil, e
		}
		for _, edge := range es {
			if edge.TargetID != id || seen[edge.SourceID] {
				continue
			}
			n, e := s.GetNode(ctx, edge.SourceID)
			if e != nil {
				continue
			}
			if n.Properties[graph.PropGraphSource] != scope {
				continue
			}
			seen[n.ID] = true
			out = append(out, n)
		}
	}
	return out, nil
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
				r.refs[ref.FilePath] = append(r.refs[ref.FilePath], FileIndexEntry(ref))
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

// Equivalent sparse layers share resolution independent of their worktree
// names. Only visible artifacts affect masking; physical scopes retain their
// ordered identities/generations so a main publication invalidates the cache.
func (v *maskedView) resolutionContentKey(ctx context.Context) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "resolution-content-v1\x00%t\x00", v.store.physical)
	if err := v.store.read(ctx, func(txn *badger.Txn) error {
		for _, scope := range v.scopes {
			if scope.index != nil {
				continue
			}
			generation, err := readGeneration(txn, scope.name)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "physical\x00%s\x00%d\x00", scope.name, generation)
		}
		return nil
	}); err != nil {
		return "", err
	}
	paths := make([]string, 0, len(v.owners))
	for p := range v.owners {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		index := v.scopes[v.owners[p]].index
		file, ok := index.File(p)
		if !ok {
			return "", fmt.Errorf("missing visible artifact %s", p)
		}
		fmt.Fprintf(h, "artifact\x00%s\x00%s\x00%s\x00%s\x00%s\x00%t\x00", p, layers.FileRepository(index.Metadata(), file), file.Blob, file.ParserVersion, file.ConfigHash, file.Deleted)
	}
	return fmt.Sprintf("content:%x", h.Sum(nil)), nil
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
		contentKey, err := v.resolutionContentKey(ctx)
		if err != nil {
			return nil, err
		}
		built := false
		shared, err := v.runtime.edges.Get(ctx, contentKey, func() (*daemonlayers.Edges, error) {
			built = true
			return v.buildResolvedEdges(ctx)
		})
		if err != nil || built {
			return shared, err
		}
		return shared.CloneWith(func(edge *graph.Edge) {
			if rank, ok := v.owners[edge.Properties[PropOwnerPath]]; ok {
				tagEdgeSource(edge, v.scopes[rank].name)
			}
		}), nil
	})
}

func (v *maskedView) buildResolvedEdges(ctx context.Context) (*daemonlayers.Edges, error) {
	r := v.resolverView()
	sources := map[string]bool{}
	for p := range r.files {
		sources[p] = true
	}
	for name, entries := range r.symbols {
		onlyGo := len(entries) > 0
		restoreGo := false
		for _, entry := range entries {
			if !strings.HasSuffix(entry.FilePath, ".go") {
				onlyGo = false
				continue
			}
			// A pinned/branch-only declaration absent from current main
			// can restore a formerly unresolved main call. This exceptional
			// case still needs referrers; ordinary overrides do not.
			found := false
			if err := v.store.read(ctx, func(txn *badger.Txn) error {
				for _, scope := range v.scopes {
					if scope.index == nil {
						if _, err := getNodeInTxn(txn, scope.name, entry.NodeID); err == nil {
							found = true
						}
					}
				}
				return nil
			}); err != nil {
				return nil, err
			}
			restoreGo = restoreGo || !found
		}
		if onlyGo && !restoreGo {
			continue
		}
		refs, err := r.entries(ctx, prefixRef, "name", name)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			// Main's Go Calls edges are materialized during sync. Replaying
			// every main referrer of a layer's symbols expands a tiny branch
			// into most of the repository on a cold direct/daemon read.
			// Changed Go sources are already in r.files; visibility masks
			// stale physical targets without relinking their callers.
			if strings.HasSuffix(ref.FilePath, ".go") && !restoreGo {
				continue
			}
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
}
