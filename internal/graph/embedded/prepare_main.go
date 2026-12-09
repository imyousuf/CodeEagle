package embedded

import (
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"sort"
)

// PrepareMain resolves against an unpublished overlay of changed parser
// artifacts. Neither parsing nor linking writes main. Old symbols/referrers
// are collected from the snapshot before any deletion loses that evidence.
func (s *BranchStore) PrepareMain(ctx context.Context, m layers.Manifest) (MainBatch, error) {
	return s.prepareMain(ctx, m, false)
}

// PrepareMainStreaming retains only paths for file-owned parser data. PublishMain
// decodes each immutable artifact as it journals that file. Callers must serialize
// publication against artifact maintenance, just as for PrepareMain.
func (s *BranchStore) PrepareMainStreaming(ctx context.Context, m layers.Manifest) (MainBatch, error) {
	return s.prepareMain(ctx, m, true)
}

func (s *BranchStore) prepareMain(ctx context.Context, m layers.Manifest, streaming bool) (MainBatch, error) {
	finish := mainPhase("prepare", fmt.Sprintf("streaming=%t", streaming))
	defer finish()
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
	sharedIDs := map[string]map[string]bool{}
	sharedEdgeIDs := map[string]map[string]bool{}
	references := map[string][]FileIndexEntry{}
	if !streaming {
		for _, binding := range index.ReferenceBindings() {
			entry := FileIndexEntry(binding)
			references[entry.FilePath] = append(references[entry.FilePath], entry)
		}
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
		sharedIDs[path] = map[string]bool{}
		sharedEdgeIDs[path] = map[string]bool{}
		for _, n := range index.FileNodesMatching(path, func(id string) bool {
			return !streaming || index.Shared(id) || priorShared[id]
		}) {
			if index.Shared(n.ID) || priorShared[n.ID] {
				batch.Shared[path] = append(batch.Shared[path], n)
				sharedIDs[path][n.ID] = true
			} else if !streaming {
				nodes = append(nodes, n)
			}
		}
		var edges []*graph.Edge
		batch.SharedEdges[path] = nil
		for _, e := range index.EdgesMatching(path, func(source, target string) bool {
			return !streaming || (index.Shared(source) && index.Shared(target))
		}) {
			if index.Shared(e.SourceID) && index.Shared(e.TargetID) {
				batch.SharedEdges[path] = append(batch.SharedEdges[path], e)
				sharedEdgeIDs[path][e.ID] = true
			} else if !streaming {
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
	if streaming {
		// Capture only immutable artifact keys and the small shared-ID sets, never
		// the resolution index (which can now be collected before publication).
		cache := s.LayerStorage().Cache()
		keys := map[string]parsecache.Key{}
		for path, f := range m.Files {
			if !f.Deleted {
				keys[path] = layers.CacheKey(m.Metadata, path, f)
			}
		}
		batch.loadFile = func(ctx context.Context, path string) (FileReplacement, error) {
			f := FileReplacement{Path: path}
			key, ok := keys[path]
			if !ok {
				return f, nil
			}
			e, hit, err := cache.Get(ctx, key)
			if err != nil {
				return f, err
			}
			if !hit {
				return f, fmt.Errorf("missing parse artifact: %s", path)
			}
			for _, n := range e.Nodes {
				if !sharedIDs[path][n.ID] {
					delete(n.Properties, "graph_source")
					delete(n.Properties, "approximate")
					f.Nodes = append(f.Nodes, n)
				}
			}
			for _, edge := range e.Edges {
				if !sharedEdgeIDs[path][edge.ID] {
					f.Edges = append(f.Edges, edge)
				}
			}
			for _, ref := range e.References {
				f.References = append(f.References, FileIndexEntry(ref))
			}
			return f, nil
		}
	}
	return batch, nil
}
