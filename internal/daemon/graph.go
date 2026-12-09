package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

var ErrReadOnly = errors.New("daemon graph client is read-only; use index requests")

// WireFilter leaves the process-local NameMatch predicate out of JSON.
type WireFilter struct {
	Type                                     graph.NodeType
	FilePath, Package, Language, NamePattern string
	Exported                                 *bool
	Properties                               map[string]string
}
type GraphRequest struct {
	Method    string
	ID        string
	EdgeType  graph.EdgeType
	Direction graph.Direction
	Filter    WireFilter
	Terms     []string
}

func HandleGraph(ctx context.Context, store graph.Store, r GraphRequest) (json.RawMessage, error) {
	var value any
	var err error
	switch r.Method {
	case "keyword_candidates":
		value, err = kitsearch.KeywordCandidates(ctx, store, r.Terms)
	case "get":
		value, err = store.GetNode(ctx, r.ID)
	case "query":
		f := r.Filter
		value, err = store.QueryNodes(ctx, graph.NodeFilter{Type: f.Type, FilePath: f.FilePath, Package: f.Package, Language: f.Language, NamePattern: f.NamePattern, Exported: f.Exported, Properties: f.Properties})
	case "edges":
		value, err = store.GetEdges(ctx, r.ID, r.EdgeType)
	case "neighbors":
		value, err = store.GetNeighbors(ctx, r.ID, r.EdgeType, r.Direction)
	case "stats":
		value, err = store.Stats(ctx)
	default:
		return nil, errors.New("unknown graph read method")
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func (g *GraphClient) KeywordCandidates(ctx context.Context, terms []string) (*kitsearch.Candidates, error) {
	var c *kitsearch.Candidates
	err := g.call(ctx, GraphRequest{Method: "keyword_candidates", Terms: terms}, &c)
	return c, err
}

// GraphClient can be shared by MCP calls: it has no mutable per-call state.
type GraphClient struct {
	Client                 *Client
	ViewRoot, RepositoryID string
	Branch                 string
}

func (g *GraphClient) call(ctx context.Context, r GraphRequest, out any) error {
	payload, err := json.Marshal(r)
	if err != nil {
		return err
	}
	response, err := g.Client.Call(ctx, Request{Operation: "graph", ViewRoot: g.ViewRoot, RepositoryID: g.RepositoryID, Payload: payload, Branch: g.Branch})
	if err != nil {
		return err
	}
	if g.Branch != "" && response.Branch != g.Branch {
		return fmt.Errorf("daemon does not support the requested branch view")
	}
	return json.Unmarshal(response.Payload, out)
}
func (g *GraphClient) GetNode(ctx context.Context, id string) (*graph.Node, error) {
	var n *graph.Node
	err := g.call(ctx, GraphRequest{Method: "get", ID: id}, &n)
	return n, err
}
func (g *GraphClient) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	var nodes []*graph.Node
	err := g.call(ctx, GraphRequest{Method: "query", Filter: WireFilter{f.Type, f.FilePath, f.Package, f.Language, f.NamePattern, f.Exported, f.Properties}}, &nodes)
	if err != nil {
		return nil, err
	}
	if f.NameMatch != nil {
		filtered := nodes[:0]
		for _, n := range nodes {
			if f.NameMatch(n.Name) {
				filtered = append(filtered, n)
			}
		}
		nodes = filtered
	}
	return nodes, nil
}
func (g *GraphClient) GetEdges(ctx context.Context, id string, t graph.EdgeType) ([]*graph.Edge, error) {
	var es []*graph.Edge
	err := g.call(ctx, GraphRequest{Method: "edges", ID: id, EdgeType: t}, &es)
	return es, err
}
func (g *GraphClient) GetNeighbors(ctx context.Context, id string, t graph.EdgeType, d graph.Direction) ([]*graph.Node, error) {
	var ns []*graph.Node
	err := g.call(ctx, GraphRequest{Method: "neighbors", ID: id, EdgeType: t, Direction: d}, &ns)
	return ns, err
}
func (g *GraphClient) Stats(ctx context.Context) (*graph.GraphStats, error) {
	var s *graph.GraphStats
	err := g.call(ctx, GraphRequest{Method: "stats"}, &s)
	return s, err
}
func (*GraphClient) Close() error                                  { return nil }
func (*GraphClient) AddNode(context.Context, *graph.Node) error    { return ErrReadOnly }
func (*GraphClient) UpdateNode(context.Context, *graph.Node) error { return ErrReadOnly }
func (*GraphClient) DeleteNode(context.Context, string) error      { return ErrReadOnly }
func (*GraphClient) AddEdge(context.Context, *graph.Edge) error    { return ErrReadOnly }
func (*GraphClient) DeleteEdge(context.Context, string) error      { return ErrReadOnly }
func (*GraphClient) DeleteByFile(context.Context, string) error    { return ErrReadOnly }

var _ graph.Store = (*GraphClient)(nil)

func (g *GraphClient) SymbolSearch(ctx context.Context, r kitsearch.SymbolRequest) (*kitsearch.SymbolResult, error) {
	payload, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	response, err := g.Client.Call(ctx, Request{Operation: r.Method, ViewRoot: g.ViewRoot, RepositoryID: g.RepositoryID, Payload: payload, Branch: g.Branch, Fresh: Fresh(ctx)})
	if err != nil {
		return nil, err
	}
	var out kitsearch.SymbolResult
	if g.Branch != "" && response.Branch != g.Branch {
		return nil, fmt.Errorf("daemon does not support the requested branch view")
	}
	if err = json.Unmarshal(response.Payload, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
