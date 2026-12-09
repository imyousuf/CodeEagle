package layers

import (
	"container/list"
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"maps"
	"sync"
)

// Edges is immutable after construction. Adjacency keeps a cached read
// proportional to the queried node's degree, not the layer's file count.
type Edges struct {
	all    []*graph.Edge
	byNode map[string][]*graph.Edge
	owners map[string]bool
	bytes  int64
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
func (e *Edges) Replaces(path string) bool { return e.owners[path] }
func (e *Edges) Query(id string, kind graph.EdgeType) []*graph.Edge {
	es := e.all
	if id != "" {
		es = e.byNode[id]
	}
	var out []*graph.Edge
	for _, edge := range es {
		if kind == "" || edge.Type == kind {
			out = append(out, cloneEdge(edge))
		}
	}
	return out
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
