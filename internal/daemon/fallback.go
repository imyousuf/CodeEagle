package daemon

import (
	"context"
	"errors"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

// ReadStore is a concurrency-safe, stateless adapter for long-lived MCP tools.
// Open is called only under the canonical owner lock, and must return a handle
// whose Close releases all database resources. A direct handle lasts one call.
type ReadStore struct {
	Database, ViewRoot, RepositoryID string
	Branch                           string
	// NeedsPrepare runs under a shared lease. Prepare runs only after that
	// reader closes and an exclusive lease has been acquired.
	NeedsPrepare   func(context.Context, graph.Store) (bool, error)
	Prepare        func(context.Context) error
	Open           func(context.Context) (graph.Store, error)
	SymbolFallback func(context.Context, graph.Store, kitsearch.SymbolRequest) (*kitsearch.SymbolResult, error)
}

func (s *ReadStore) KeywordCandidates(ctx context.Context, terms []string) (*kitsearch.Candidates, error) {
	g, done, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return kitsearch.KeywordCandidates(ctx, g, terms)
}

func (s *ReadStore) acquire(ctx context.Context) (graph.Store, func(), error) {
	if Fresh(ctx) {
		client, lease, err := ConnectOrLock(ctx, s.Database)
		if err != nil {
			return nil, nil, err
		}
		if client != nil {
			return &GraphClient{Client: client, ViewRoot: s.ViewRoot, RepositoryID: s.RepositoryID, Branch: s.Branch}, func() {}, nil
		}
		if s.Prepare == nil || s.Open == nil {
			lease.Close()
			return nil, nil, errors.New("fresh requires direct store preparation")
		}
		if err := s.Prepare(ctx); err != nil {
			lease.Close()
			return nil, nil, err
		}
		g, err := s.Open(ctx)
		if err != nil {
			lease.Close()
			return nil, nil, err
		}
		return g, func() { g.Close(); lease.Close() }, nil
	}
	return s.acquirePrepared(ctx, 0)
}
func (s *ReadStore) acquirePrepared(ctx context.Context, attempts int) (graph.Store, func(), error) {
	client, lock, err := ConnectOrReadLock(ctx, s.Database)
	if err != nil {
		return nil, nil, err
	}
	if client != nil {
		return &GraphClient{Client: client, ViewRoot: s.ViewRoot, RepositoryID: s.RepositoryID, Branch: s.Branch}, func() {}, nil
	}
	if s.Open == nil {
		lock.Close()
		return nil, nil, errors.New("direct store opener is missing")
	}
	store, err := s.Open(ctx)
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	if s.NeedsPrepare != nil {
		needed, err := s.NeedsPrepare(ctx, store)
		if err != nil || needed {
			store.Close()
			lock.Close()
			if err != nil {
				return nil, nil, err
			}
			if attempts >= 3 {
				return nil, nil, errors.New("view changed repeatedly during lazy acquisition; retry the query")
			}
			client, lease, err := ConnectOrLock(ctx, s.Database)
			if err != nil {
				return nil, nil, err
			}
			if client != nil {
				return &GraphClient{Client: client, ViewRoot: s.ViewRoot, RepositoryID: s.RepositoryID, Branch: s.Branch}, func() {}, nil
			}
			// Recheck discovery while holding the lease; no shared handle from
			// this call remains open during preparation.
			if c, e := Discover(s.Database); e == nil {
				if _, e = c.Call(ctx, Request{Operation: "ping"}); e == nil {
					lease.Close()
					return &GraphClient{Client: c, ViewRoot: s.ViewRoot, RepositoryID: s.RepositoryID, Branch: s.Branch}, func() {}, nil
				}
			}
			if s.Prepare == nil {
				lease.Close()
				return nil, nil, errors.New("direct store preparation is missing")
			}
			err = s.Prepare(ctx)
			lease.Close()
			if err != nil {
				return nil, nil, err
			}
			return s.acquirePrepared(ctx, attempts+1)
		}
	}
	return store, func() { store.Close(); lock.Close() }, nil
}
func (s *ReadStore) GetNode(ctx context.Context, id string) (*graph.Node, error) {
	g, done, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return g.GetNode(ctx, id)
}
func (s *ReadStore) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	g, done, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return g.QueryNodes(ctx, f)
}
func (s *ReadStore) GetEdges(ctx context.Context, id string, t graph.EdgeType) ([]*graph.Edge, error) {
	g, done, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return g.GetEdges(ctx, id, t)
}
func (s *ReadStore) GetNeighbors(ctx context.Context, id string, t graph.EdgeType, d graph.Direction) ([]*graph.Node, error) {
	g, done, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return g.GetNeighbors(ctx, id, t, d)
}
func (s *ReadStore) Stats(ctx context.Context) (*graph.GraphStats, error) {
	g, done, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return g.Stats(ctx)
}
func (*ReadStore) Close() error                                  { return nil }
func (*ReadStore) AddNode(context.Context, *graph.Node) error    { return ErrReadOnly }
func (*ReadStore) UpdateNode(context.Context, *graph.Node) error { return ErrReadOnly }
func (*ReadStore) DeleteNode(context.Context, string) error      { return ErrReadOnly }
func (*ReadStore) AddEdge(context.Context, *graph.Edge) error    { return ErrReadOnly }
func (*ReadStore) DeleteEdge(context.Context, string) error      { return ErrReadOnly }
func (*ReadStore) DeleteByFile(context.Context, string) error    { return ErrReadOnly }

var _ graph.Store = (*ReadStore)(nil)

func (s *ReadStore) SymbolSearch(ctx context.Context, r kitsearch.SymbolRequest) (*kitsearch.SymbolResult, error) {
	g, done, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var result *kitsearch.SymbolResult
	if remote, ok := g.(kitsearch.SymbolSearcher); ok {
		result, err = remote.SymbolSearch(ctx, r)
	} else if s.SymbolFallback != nil {
		result, err = s.SymbolFallback(ctx, g, r)
	} else {
		return nil, errors.New("symbol index reader is missing")
	}
	return result, err
}
