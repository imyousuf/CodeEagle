package layers

import (
	"container/list"
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"maps"
	"slices"
	"sync"
)

// EdgeResolver computes layer edges on demand for the caller's live snapshot.
// ResolveTarget returns edges incident to id (filtered by kind when non-empty)
// and the source file paths whose foreground/cross_file edges are replaced.
// Returning handled=false falls back to ResolveAll.
type EdgeResolver interface {
	ResolveTarget(id string, kind graph.EdgeType) (edges []*graph.Edge, replaces map[string]bool, handled bool)
	ResolveAll() (*Edges, error)
}

type targetCacheKey struct {
	id           string
	kind         graph.EdgeType
	incomingOnly bool
}

type targetCacheEntry struct {
	edges    []*graph.Edge
	replaces map[string]bool
}

const maxCachedTargets = 4096

type lazyEdgeState struct {
	mu      sync.Mutex
	full    *Edges
	targets map[targetCacheKey]*targetCacheEntry
	byName  map[string]*Edges
}

// Edges is immutable after construction (or lazily populated behind a shared
// content-keyed cache). Adjacency keeps a cached read proportional to the
// queried node's degree, not the layer's file count.
type Edges struct {
	all          []*graph.Edge
	byNode       map[string][]*graph.Edge
	owners       map[string]bool
	bytes        int64
	lazy         *lazyEdgeState
	transform    func(*graph.Edge)
	resolver     EdgeResolver
	incomingOnly bool
	lastReplaces map[string]bool
}

// NewLazyEdges creates a content-keyed placeholder whose edges are resolved on
// demand per queried node (or in full when Query("", ...) is called).
func NewLazyEdges() *Edges {
	return &Edges{
		lazy: &lazyEdgeState{
			targets: map[targetCacheKey]*targetCacheEntry{},
			byName:  map[string]*Edges{},
		},
		bytes: 1024,
	}
}

// ShareWith returns a lightweight view-specific wrapper sharing the receiver's
// lazy resolution cache while retagging returned edges via transform.
func (e *Edges) ShareWith(transform func(*graph.Edge)) *Edges {
	if e.lazy == nil {
		return e.CloneWith(transform)
	}
	return &Edges{
		lazy:      e.lazy,
		transform: transform,
		bytes:     512,
	}
}

// Bind returns a request-scoped wrapper bound to resolver for a single
// snapshot read. The returned value must not be cached across requests.
func (e *Edges) Bind(resolver EdgeResolver, incomingOnly bool) *Edges {
	if e.lazy == nil {
		return e
	}
	return &Edges{
		lazy:         e.lazy,
		transform:    e.transform,
		resolver:     resolver,
		incomingOnly: incomingOnly,
	}
}

// GetOrBuildNamed coalesces and caches name-scoped targeted resolution results
// as an adjacency-indexed *Edges so multi-definition queries (e.g. an interface
// and its implementing methods sharing a name) resolve once and look up each
// target in O(degree).
func (e *Edges) GetOrBuildNamed(key string, build func() ([]*graph.Edge, map[string]bool)) (*Edges, map[string]bool) {
	if e == nil || e.lazy == nil {
		es, rep := build()
		built := NewEdges(es, rep)
		return built, built.owners
	}
	e.lazy.mu.Lock()
	if entry := e.lazy.byName[key]; entry != nil {
		e.lazy.mu.Unlock()
		return entry, entry.owners
	}
	e.lazy.mu.Unlock()
	edges, replaces := build()
	built := NewEdges(edges, replaces)
	e.lazy.mu.Lock()
	if existing := e.lazy.byName[key]; existing != nil {
		e.lazy.mu.Unlock()
		return existing, existing.owners
	}
	if len(e.lazy.byName) >= maxCachedTargets {
		clear(e.lazy.byName)
	}
	e.lazy.byName[key] = built
	e.lazy.mu.Unlock()
	return built, built.owners
}

func NewEdges(edges []*graph.Edge, owners map[string]bool) *Edges {
	e := &Edges{byNode: map[string][]*graph.Edge{}, owners: maps.Clone(owners)}
	for _, edge := range edges {
		c := cloneEdge(edge)
		e.all = append(e.all, c)
		e.byNode[c.SourceID] = append(e.byNode[c.SourceID], c)
		if c.SourceID != c.TargetID {
			e.byNode[c.TargetID] = append(e.byNode[c.TargetID], c)
		}
	}
	// Conservative charge for owned structs, maps, adjacency slices and
	// strings. Shared string backing storage is deliberately charged again.
	e.bytes = 256
	for path := range e.owners {
		e.bytes += int64(256 + len(path))
	}
	for _, edge := range e.all {
		e.bytes += int64(256 + len(edge.ID) + len(edge.SourceID) + len(edge.TargetID) + len(edge.Type))
		for key, value := range edge.Properties {
			e.bytes += int64(128 + len(key) + len(value))
		}
	}
	for id, adj := range e.byNode {
		e.bytes += int64(128 + len(id) + 16*cap(adj))
	}
	return e
}

// CloneWith transforms independent edges while retaining the entire source
// replacement set, including files which resolve to no edges. The receiver
// and all returned Query values remain immutable and isolated.
func (e *Edges) CloneWith(transform func(*graph.Edge)) *Edges {
	edges := e.Query("", "")
	if transform != nil {
		for _, edge := range edges {
			transform(edge)
		}
	}
	return NewEdges(edges, e.owners)
}
func cloneEdge(e *graph.Edge) *graph.Edge {
	c := *e
	c.Properties = maps.Clone(e.Properties)
	return &c
}
func (e *Edges) Replaces(path string) bool {
	if e.lastReplaces != nil {
		return e.lastReplaces[path]
	}
	if e.lazy != nil {
		e.lazy.mu.Lock()
		full := e.lazy.full
		e.lazy.mu.Unlock()
		if full != nil {
			return full.owners[path]
		}
		return false
	}
	return e.owners[path]
}

// ReplacedPaths reports the sources already resolved by this view. It never
// triggers resolution; a cold aggregate build uses the fully resolved set,
// including sources that now produce zero edges.
func (e *Edges) ReplacedPaths() []string {
	if e.lastReplaces != nil {
		return slices.Sorted(maps.Keys(e.lastReplaces))
	}
	if e.lazy != nil {
		e.lazy.mu.Lock()
		defer e.lazy.mu.Unlock()
		if e.lazy.full != nil {
			return slices.Sorted(maps.Keys(e.lazy.full.owners))
		}
		return nil
	}
	return slices.Sorted(maps.Keys(e.owners))
}

func (e *Edges) cloneAndTransform(es []*graph.Edge, kind graph.EdgeType) []*graph.Edge {
	var out []*graph.Edge
	for _, edge := range es {
		if kind == "" || edge.Type == kind {
			c := cloneEdge(edge)
			if e.transform != nil {
				e.transform(c)
			}
			out = append(out, c)
		}
	}
	return out
}

func (e *Edges) Query(id string, kind graph.EdgeType) []*graph.Edge {
	if e.lazy != nil {
		e.lazy.mu.Lock()
		full := e.lazy.full
		var cached *targetCacheEntry
		if full == nil && id != "" {
			cached = e.lazy.targets[targetCacheKey{id: id, kind: kind, incomingOnly: e.incomingOnly}]
			if cached == nil && e.incomingOnly {
				cached = e.lazy.targets[targetCacheKey{id: id, kind: kind, incomingOnly: false}]
			}
		}
		e.lazy.mu.Unlock()
		if full != nil {
			e.lastReplaces = full.owners
			return e.cloneAndTransform(full.Query(id, kind), "")
		}
		if cached != nil {
			e.lastReplaces = cached.replaces
			return e.cloneAndTransform(cached.edges, kind)
		}
		if id != "" && e.resolver != nil {
			edges, replaces, handled := e.resolver.ResolveTarget(id, kind)
			if handled {
				stored := make([]*graph.Edge, len(edges))
				for i, edge := range edges {
					stored[i] = cloneEdge(edge)
				}
				repCopy := maps.Clone(replaces)
				e.lazy.mu.Lock()
				if len(e.lazy.targets) >= maxCachedTargets {
					clear(e.lazy.targets)
				}
				e.lazy.targets[targetCacheKey{id: id, kind: kind, incomingOnly: e.incomingOnly}] = &targetCacheEntry{edges: stored, replaces: repCopy}
				e.lazy.mu.Unlock()
				e.lastReplaces = repCopy
				return e.cloneAndTransform(stored, kind)
			}
		}
		if e.resolver != nil {
			built, err := e.resolver.ResolveAll()
			if err == nil && built != nil {
				e.lazy.mu.Lock()
				if e.lazy.full == nil {
					e.lazy.full = built
				}
				full = e.lazy.full
				e.lazy.mu.Unlock()
				e.lastReplaces = full.owners
				return e.cloneAndTransform(full.Query(id, kind), "")
			}
		}
		return nil
	}
	es := e.all
	if id != "" {
		es = e.byNode[id]
	}
	return e.cloneAndTransform(es, kind)
}

type edgeFlight struct {
	done  chan struct{}
	value *Edges
	err   error
}

// EdgeCache belongs to one database owner. Callers supply snapshot identities
// (view generations, or visible artifacts and physical generations). Both tiers
// share an LRU budget. Failed and oversized builds are returned uncached.
type EdgeCache struct {
	// Set before use; zero selects 128 entries / 64 MiB of charged data.
	MaxEntries   int
	MaxBytes     int64
	mu           sync.Mutex
	values       map[string]*list.Element
	flights      map[string]*edgeFlight
	lru          list.List
	bytes        int64
	hits, builds uint64
}

type EdgeCacheStats struct {
	Entries      int
	Bytes        int64
	Hits, Builds uint64
}

// Stats reports charged retained data and coalesced build counts for diagnostics.
func (c *EdgeCache) Stats() EdgeCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return EdgeCacheStats{len(c.values), c.bytes, c.hits, c.builds}
}

type edgeEntry struct {
	key   string
	value *Edges
	bytes int64
}

func (c *EdgeCache) evict() {
	e := c.lru.Back()
	if e == nil {
		return
	}
	entry := e.Value.(edgeEntry)
	delete(c.values, entry.key)
	c.bytes -= entry.bytes
	c.lru.Remove(e)
}

func (c *EdgeCache) Get(ctx context.Context, key string, build func() (*Edges, error)) (*Edges, error) {
	c.mu.Lock()
	if v := c.values[key]; v != nil {
		c.hits++
		c.lru.MoveToFront(v)
		c.mu.Unlock()
		return v.Value.(edgeEntry).value, nil
	}
	if f := c.flights[key]; f != nil {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.done:
			return f.value, f.err
		}
	}
	if c.values == nil {
		c.values = map[string]*list.Element{}
		c.flights = map[string]*edgeFlight{}
	}
	f := &edgeFlight{done: make(chan struct{})}
	c.builds++
	c.flights[key] = f
	c.mu.Unlock()
	v, err := build()
	c.mu.Lock()
	defer c.mu.Unlock()
	count, budget := c.MaxEntries, c.MaxBytes
	if count <= 0 {
		count = 128
	}
	if budget <= 0 {
		budget = 64 << 20
	}
	if err == nil && v != nil {
		charge := v.bytes + int64(128+len(key))
		if charge <= budget {
			for len(c.values) > 0 && (len(c.values) >= count || c.bytes+charge > budget) {
				c.evict()
			}
			c.values[key] = c.lru.PushFront(edgeEntry{key, v, charge})
			c.bytes += charge
		}
	}
	f.value, f.err = v, err
	delete(c.flights, key)
	close(f.done)
	return v, err
}
