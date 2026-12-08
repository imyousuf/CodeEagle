package layers

import (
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
	return e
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

// EdgeCache belongs to one database owner. Keys contain the ordered view's
// scope generations read in its snapshot, including main. Old readers cannot
// install results under a new generation. Failed builds are never cached.
type EdgeCache struct {
	mu      sync.Mutex
	values  map[string]*Edges
	flights map[string]*edgeFlight
}

func (c *EdgeCache) Get(ctx context.Context, key string, build func() (*Edges, error)) (*Edges, error) {
	c.mu.Lock()
	if v := c.values[key]; v != nil {
		c.mu.Unlock()
		return v, nil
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
		c.values = map[string]*Edges{}
		c.flights = map[string]*edgeFlight{}
	}
	f := &edgeFlight{done: make(chan struct{})}
	c.flights[key] = f
	c.mu.Unlock()
	v, err := build()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		if len(c.values) >= 128 {
			for k := range c.values {
				delete(c.values, k)
				break
			}
		}
		c.values[key] = v
	}
	f.value, f.err = v, err
	delete(c.flights, key)
	close(f.done)
	return v, err
}
