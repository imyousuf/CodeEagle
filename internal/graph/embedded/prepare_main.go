package embedded

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"sort"
)

// PrepareMain resolves against an unpublished overlay of changed parser
// artifacts. Neither parsing nor linking writes main. Old symbols/referrers
// are collected from the snapshot before any deletion loses that evidence.
func (s *BranchStore) PrepareMain(ctx context.Context, m layers.Manifest) (MainBatch, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	index, err := layers.BuildIndex(ctx, s.LayerStorage().Cache(), m)
	if err != nil {
		return MainBatch{}, err
	}
	v := &maskedView{store: s, scopes: []readScope{{name: "@prepare", index: index}, {name: s.writeBranch}}, owners: map[string]int{}}
	paths := make([]string, 0, len(m.Files))
	for p := range m.Files {
		paths = append(paths, p)
		v.owners[p] = 0
	}
	sort.Strings(paths)
	r := v.resolverView()
	sources := map[string]bool{}
	names := map[string]bool{}
	batch := MainBatch{Linked: map[string][]*graph.Edge{}, Shared: map[string][]*graph.Node{}, SharedEdges: map[string][]*graph.Edge{}}
	references := map[string][]FileIndexEntry{}
	for _, binding := range index.ReferenceBindings() {
		entry := FileIndexEntry(binding)
		references[entry.FilePath] = append(references[entry.FilePath], entry)
	}
	physical := s.PhysicalView(s.writeBranch, []string{s.writeBranch})
	for _, path := range paths {
		sources[path] = true
		priorShared, err := s.sharedFileIDs(ctx, path)
		if err != nil {
			return batch, err
		}
		var nodes []*graph.Node
		batch.Shared[path] = nil
		for _, n := range index.FileNodes(path) {
			if index.Shared(n.ID) || priorShared[n.ID] {
				batch.Shared[path] = append(batch.Shared[path], n)
			} else {
				nodes = append(nodes, n)
			}
		}
		var edges []*graph.Edge
		batch.SharedEdges[path] = nil
		for _, e := range index.Edges(path) {
			if index.Shared(e.SourceID) && index.Shared(e.TargetID) {
				batch.SharedEdges[path] = append(batch.SharedEdges[path], e)
			} else {
				edges = append(edges, e)
			}
		}
		batch.Files = append(batch.Files, FileReplacement{Path: path, Nodes: nodes, Edges: edges, References: references[path]})
		old, err := physical.DefinedSymbols(ctx, path)
		if err != nil {
			return batch, err
		}
		for _, sym := range old {
			names[sym.Name] = true
		}
		ns, err := physical.QueryNodes(ctx, graph.NodeFilter{FilePath: path})
		if err != nil {
			return batch, err
		}
		for _, n := range ns {
			es, err := physical.GetEdges(ctx, n.ID, "")
			if err != nil {
				return batch, err
			}
			for _, e := range es {
				if p := e.Properties[PropOwnerPath]; p != "" {
					sources[p] = true
				}
			}
		}
	}
	for name := range r.symbols {
		names[name] = true
	}
	for name := range names {
		refs, err := physical.ReferencesTo(ctx, name)
		if err != nil {
			return batch, err
		}
		for _, ref := range refs {
			sources[ref.FilePath] = true
		}
	}
	paths = nil
	for p := range sources {
		paths = append(paths, p)
		batch.Linked[p] = nil
	}
	sort.Strings(paths)
	resolver, err := linker.NewResolver(ctx, r)
	if err != nil {
		return batch, err
	}
	es, err := resolver.ResolveFiles(ctx, paths)
	if err != nil {
		return batch, err
	}
	for _, e := range es {
		p := e.Properties[PropOwnerPath]
		batch.Linked[p] = append(batch.Linked[p], e)
	}
	// @prepare is private provenance, never persisted.
	for _, f := range batch.Files {
		for _, n := range f.Nodes {
			delete(n.Properties, "graph_source")
			delete(n.Properties, "approximate")
		}
	}
	return batch, nil
}
