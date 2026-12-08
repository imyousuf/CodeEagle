package embedded

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/dgraph-io/badger/v4"
	daemonlayers "github.com/imyousuf/CodeEagle/internal/daemon/layers"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type layerRuntime struct {
	once  sync.Once
	cache *daemonlayers.Cache
	edges daemonlayers.EdgeCache
}
type readScope struct {
	name  string
	index *layers.Index
}
type maskedView struct {
	store   *BranchStore
	runtime *layerRuntime
	scopes  []readScope
	owners  map[string]int
}

// layerView must run inside snapshotContext. Never treat a corrupt/missing
// artifact as an absent layer: that would silently expose fallback content.
func (s *BranchStore) layerView(ctx context.Context) (*maskedView, error) {
	if s.physical {
		return nil, nil
	}
	// Keep unlayered reads on their original path, including watch's
	// post-cancellation bookkeeping. Presence checks share the caller's txn;
	// only actual manifests need cache decoding and layer construction.
	present := map[string]bool{}
	if err := s.read(ctx, func(txn *badger.Txn) error {
		for _, scope := range s.readBranches {
			_, err := txn.Get([]byte("lm\x00" + scope + "\x00"))
			if err == badger.ErrKeyNotFound {
				continue
			}
			if err != nil {
				return err
			}
			present[scope] = true
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(present) == 0 {
		return nil, nil
	}
	runtime := s.layerRuntime
	if runtime == nil {
		runtime = &layerRuntime{}
	} // internal admin/test handles
	runtime.once.Do(func() { b := s.LayerStorage(); runtime.cache = daemonlayers.New(layers.NewStore(b), b.Cache(), 512) })
	v := &maskedView{store: s, runtime: runtime, owners: map[string]int{}}
	active := false
	for rank, scope := range s.readBranches {
		var i *layers.Index
		if present[scope] {
			var err error
			i, err = runtime.cache.Get(ctx, scope)
			if err != nil {
				return nil, err
			}
		}
		v.scopes = append(v.scopes, readScope{scope, i})
		if i != nil {
			active = true
			for path := range i.Files() {
				if _, exists := v.owners[path]; !exists {
					v.owners[path] = rank
				}
			}
		}
	}
	if !active {
		return nil, nil
	}
	return v, nil
}
func (s *BranchStore) HasLayers(ctx context.Context) (bool, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	v, err := s.layerView(ctx)
	return v != nil, err
}

// LayerOwnsPath is used to suppress main vectors until layer vectors exist.
func (s *BranchStore) LayerOwnsPath(ctx context.Context, path string) (bool, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	v, err := s.layerView(ctx)
	if err != nil || v == nil {
		return false, err
	}
	_, ok := v.owners[path]
	return ok, nil
}
func (v *maskedView) visible(path string, rank int) bool {
	if v.scopes[rank].name == MeetingScope || v.scopes[rank].name == RelationScope {
		return true
	}
	owner, ok := v.owners[path]
	return !ok || owner >= rank
}
func (v *maskedView) tag(n *graph.Node, scope string) {
	tagNodeSource(n, scope)
	if n.FilePath == "" && scope != MeetingScope && scope != RelationScope {
		n.Properties["approximate"] = "true"
	}
}
func (v *maskedView) node(ctx context.Context, id string) (*graph.Node, error) {
	var result *graph.Node
	err := v.store.read(ctx, func(txn *badger.Txn) error {
		for rank, scope := range v.scopes {
			var n *graph.Node
			if scope.index != nil {
				n = scope.index.Node(id)
				if n != nil && n.FilePath == "" {
					continue
				}
			} else {
				var err error
				n, err = getNodeInTxn(txn, scope.name, id)
				if err != nil {
					continue
				}
			}
			if n == nil || !v.visible(n.FilePath, rank) {
				continue
			}
			v.tag(n, scope.name)
			result = n
			return nil
		}
		return fmt.Errorf("get node %s: not found in view", id)
	})
	return result, err
}
func (v *maskedView) nodes(ctx context.Context, filter graph.NodeFilter) ([]*graph.Node, error) {
	seen := map[string]bool{}
	var out []*graph.Node
	err := v.store.read(ctx, func(txn *badger.Txn) error {
		for rank, scope := range v.scopes {
			visit := func(n *graph.Node) bool {
				if seen[n.ID] || !v.visible(n.FilePath, rank) {
					return true
				}
				seen[n.ID] = true
				v.tag(n, scope.name)
				if graph.Matches(n, filter) {
					out = append(out, n)
				}
				return true
			}
			if scope.index != nil {
				for _, n := range scope.index.Nodes() {
					if n.FilePath != "" {
						visit(n)
					}
				}
			} else if err := scanBranchNodes(txn, scope.name, visit); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// Edges with no historical owner are conservatively attributed to their
// physical source node. Layer-local and read-time resolved edges come from
// the snapshot's generation-keyed adjacency cache.
func (v *maskedView) edges(ctx context.Context, nodeID string, kind graph.EdgeType) ([]*graph.Edge, error) {
	resolved, err := v.resolvedEdges(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := resolved.Query(nodeID, kind)
	for _, e := range out {
		seen[e.ID] = true
	}
	err = v.store.read(ctx, func(txn *badger.Txn) error {
		for rank, scope := range v.scopes {
			visit := func(e *graph.Edge, owner string) {
				if seen[e.ID] {
					return
				}
				seen[e.ID] = true
				if owner == "" {
					owner = e.Properties[PropOwnerPath]
				}
				if resolved.Replaces(owner) && (e.Properties["linker_lane"] == "foreground" || e.Properties["kind"] == "cross_file") {
					return
				}
				if owner == "" {
					if n, err := getNodeInTxn(txn, scope.name, e.SourceID); err == nil {
						owner = n.FilePath
					}
				}
				if !v.visible(owner, rank) || (kind != "" && e.Type != kind) || (nodeID != "" && e.SourceID != nodeID && e.TargetID != nodeID) {
					return
				}
				if _, err := v.node(ctx, e.SourceID); err != nil {
					return
				}
				if _, err := v.node(ctx, e.TargetID); err != nil {
					return
				}
				tagEdgeSource(e, scope.name)
				out = append(out, e)
			}
			if scope.index != nil {
				continue
			}
			if nodeID != "" {
				fwd, err := scanIndexPrefix(txn, buildEdgeIndexPrefix(prefixIdxEdge, scope.name, nodeID, ""))
				if err != nil {
					return err
				}
				rev, err := scanIndexPrefix(txn, buildEdgeIndexPrefix(prefixIdxReverseEdge, scope.name, nodeID, ""))
				if err != nil {
					return err
				}
				for _, id := range append(fwd, rev...) {
					e, err := getEdgeInTxn(txn, scope.name, id)
					if err == nil {
						visit(e, "")
					}
				}
				continue
			}
			prefix := []byte(prefixEdge + scope.name + ":")
			opts := badger.DefaultIteratorOptions
			opts.Prefix = prefix
			it := txn.NewIterator(opts)
			for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
				var e graph.Edge
				if err := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &e) }); err != nil {
					it.Close()
					return err
				}
				visit(&e, "")
			}
			it.Close()
		}
		return nil
	})
	return out, err
}
