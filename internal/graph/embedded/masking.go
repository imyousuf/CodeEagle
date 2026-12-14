package embedded

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/dgraph-io/badger/v4"
	daemonlayers "github.com/imyousuf/CodeEagle/internal/daemon/layers"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type layerRuntime struct {
	once          sync.Once
	cache         *daemonlayers.Cache
	edges         daemonlayers.EdgeCache
	viewsMu       sync.Mutex
	views         map[string]*maskedView
	physicalMu    sync.Mutex
	physicalViews map[string]*maskedView
}
type readScope struct {
	name  string
	index *layers.Index
}
type maskedView struct {
	physicalAggregate bool
	aggregateMu       sync.Mutex
	aggregates        map[string]*aggregateDelta
	store             *BranchStore
	runtime           *layerRuntime
	scopes            []readScope
	owners            map[string]int
	cardinalityMu     sync.Mutex
	cardinality       map[string]int
}

// layerView must run inside snapshotContext. Never treat a corrupt/missing
// artifact as an absent layer: that would silently expose fallback content.
func (s *BranchStore) layerView(ctx context.Context) (*maskedView, error) {
	// Keep unlayered reads on their original path, including watch's
	// post-cancellation bookkeeping. Presence checks share the caller's txn;
	// only actual manifests need cache decoding and layer construction.
	present := map[string]bool{}
	retired := map[string]bool{}
	var signature strings.Builder
	signature.WriteString(s.writeBranch)
	if s.physical {
		signature.WriteByte(1)
	}
	if err := s.read(ctx, func(txn *badger.Txn) error {
		for _, scope := range s.readBranches {
			signature.WriteByte(0)
			signature.WriteString(scope)
			signature.WriteByte(0)
			if s.physical {
				_, err := txn.Get(retiredKey(scope))
				if err == nil {
					retired[scope] = true
					signature.WriteByte('r')
				} else if err != badger.ErrKeyNotFound {
					return err
				}
				continue
			}
			_, err := txn.Get([]byte("lm\x00" + scope + "\x00"))
			if err == badger.ErrKeyNotFound {
				_, err = txn.Get(retiredKey(scope))
				if err == nil {
					retired[scope] = true
					signature.WriteByte('r')
				} else if err != badger.ErrKeyNotFound {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			present[scope] = true
			generation, err := readGeneration(txn, scope)
			if err != nil {
				return err
			}
			signature.WriteString(strconv.FormatUint(generation, 10))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(present) == 0 && len(retired) == 0 {
		return nil, nil
	}
	runtime := s.layerRuntime
	if runtime == nil {
		runtime = &layerRuntime{}
	} // internal admin/test handles
	key := signature.String()
	runtime.viewsMu.Lock()
	cached := runtime.views[key]
	runtime.viewsMu.Unlock()
	if cached != nil {
		return cached, nil
	}
	runtime.once.Do(func() { b := s.LayerStorage(); runtime.cache = daemonlayers.New(layers.NewStore(b), b.Cache(), 512) })
	v := &maskedView{store: s, runtime: runtime, owners: map[string]int{}}
	active := false
	for rank, scope := range s.readBranches {
		var i *layers.Index
		if retired[scope] {
			i = &layers.Index{}
		} else if present[scope] {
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
	runtime.viewsMu.Lock()
	if runtime.views == nil {
		runtime.views = map[string]*maskedView{}
	}
	if len(runtime.views) >= 128 {
		for old := range runtime.views {
			delete(runtime.views, old)
			break
		}
	}
	runtime.views[key] = v
	runtime.viewsMu.Unlock()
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
	if snapshot, ok := ctx.Value(snapshotKey{}).(snapshotTxn); ok && snapshot.db == v.store.db {
		if cached := snapshot.pointNodes[v][id]; cached != nil {
			copy := *cached
			copy.Properties = maps.Clone(cached.Properties)
			copy.Metrics = maps.Clone(cached.Metrics)
			return &copy, nil
		}
	}
	var result *graph.Node
	err := v.store.read(ctx, func(txn *badger.Txn) error {
		for rank, scope := range v.scopes {
			var n *graph.Node
			if scope.index != nil {
				n = scope.index.Node(id)
			} else {
				var err error
				observeLookup(ctx, scope.name)
				n, err = getNodeInTxn(txn, scope.name, id)
				if err != nil {
					continue
				}
			}
			if n == nil {
				continue
			}
			var err error
			n, err = v.visibleNode(ctx, n, rank)
			if err != nil {
				return err
			}
			if n == nil {
				continue
			}
			v.tag(n, scope.name)
			result = n
			return nil
		}
		return fmt.Errorf("get node %s: not found in view", id)
	})
	if err == nil && result != nil {
		if snapshot, ok := ctx.Value(snapshotKey{}).(snapshotTxn); ok && snapshot.db == v.store.db {
			if snapshot.pointNodes[v] == nil {
				snapshot.pointNodes[v] = map[string]*graph.Node{}
			}
			copy := *result
			copy.Properties = maps.Clone(result.Properties)
			copy.Metrics = maps.Clone(result.Metrics)
			snapshot.pointNodes[v][id] = &copy
		}
	}
	return result, err
}
func (v *maskedView) nodes(ctx context.Context, filter graph.NodeFilter) ([]*graph.Node, error) {
	if snapshot, ok := ctx.Value(snapshotKey{}).(snapshotTxn); ok && snapshot.db == v.store.db {
		if cached, ok := snapshot.nodes[v]; ok {
			var out []*graph.Node
			for _, n := range cached {
				if graph.Matches(n, filter) {
					copy := *n
					copy.Properties = maps.Clone(n.Properties)
					copy.Metrics = maps.Clone(n.Metrics)
					out = append(out, &copy)
				}
			}
			return out, nil
		}
	}
	seen := map[string]bool{}
	var out []*graph.Node
	physicalScopes := 0
	for _, scope := range v.scopes {
		if scope.index == nil {
			physicalScopes++
		}
	}
	err := v.store.read(ctx, func(txn *badger.Txn) error {
		for rank, scope := range v.scopes {
			var visibilityErr error
			visit := func(n *graph.Node) bool {
				if scope.index == nil {
					observeLookup(ctx, scope.name)
				}
				if seen[n.ID] {
					return true
				}
				n, visibilityErr = v.visibleNode(ctx, n, rank)
				if visibilityErr != nil {
					return false
				}
				if n == nil {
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
					if !visit(n) {
						break
					}
				}
			} else if physicalScopes == 1 && (filter.FilePath != "" || filter.Type != "" || filter.Package != "") {
				// Higher layer nodes are already visited, and their paths mask
				// this scope. Narrow main through its existing indexes; apply
				// the caller's remaining predicates only after visibility.
				narrow := graph.NodeFilter{FilePath: filter.FilePath, Type: filter.Type, Package: filter.Package}
				nodes, err := v.store.View(scope.name, []string{scope.name}).QueryNodes(ctx, narrow)
				if err != nil {
					return err
				}
				for _, n := range nodes {
					if !visit(n) {
						break
					}
				}
			} else {
				if err := scanBranchNodes(txn, scope.name, visit); err != nil {
					return err
				}
			}
			if visibilityErr != nil {
				return visibilityErr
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
	return v.edgesWithNodes(ctx, nodeID, kind, nil)
}

func (v *maskedView) edgesWithNodes(ctx context.Context, nodeID string, kind graph.EdgeType, visible map[string]bool) ([]*graph.Edge, error) {
	if nodeID == "" && visible == nil {
		nodes, err := v.nodes(ctx, graph.NodeFilter{})
		if err != nil {
			return nil, err
		}
		visible = make(map[string]bool, len(nodes))
		for _, n := range nodes {
			visible[n.ID] = true
		}
	}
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
			var sharedErr error
			visit := func(e *graph.Edge, owner string) {
				if seen[e.ID] {
					return
				}
				seen[e.ID] = true
				if e.Properties[parserShared] == "true" {
					cs, err := sharedEdgeContributors(txn, scope.name, e.ID)
					if err != nil {
						sharedErr = err
						return
					}
					found := false
					for _, path := range slices.Sorted(maps.Keys(cs)) {
						if v.visible(path, rank) {
							e = cs[path]
							owner = path
							found = true
							break
						}
					}
					if !found {
						return
					}
				}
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
				if visible != nil {
					if !visible[e.SourceID] || !visible[e.TargetID] {
						return
					}
				} else {
					if _, err := v.node(ctx, e.SourceID); err != nil {
						return
					}
					if _, err := v.node(ctx, e.TargetID); err != nil {
						return
					}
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
				if sharedErr != nil {
					return sharedErr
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
			if sharedErr != nil {
				return sharedErr
			}
		}
		return nil
	})
	return out, err
}
