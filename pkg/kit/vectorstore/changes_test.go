package vectorstore

import (
	"context"
	"errors"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
	"testing"
)

type noScans struct{ graph.Store }

func (g noScans) QueryNodes(context.Context, graph.NodeFilter) ([]*graph.Node, error) {
	return nil, errors.New("unexpected full graph scan")
}

func TestScopedChangesOnlyReadTheirNodesAndCountRealChanges(t *testing.T) {
	ctx := context.Background()
	g := memstore.New()
	a := &graph.Node{ID: "a", Type: graph.NodeDocument, DocComment: "alpha"}
	b := &graph.Node{ID: "b", Type: graph.NodeDocument, DocComment: "beta"}
	c := &graph.Node{ID: "c", Type: graph.NodeDocument, DocComment: "gamma"}
	for _, n := range []*graph.Node{a, b, c} {
		g.AddNode(ctx, n)
	}
	e := &mockEmbedder{dims: 32}
	vs := New(noScans{g}, e, NewMemoryPersistence())
	if err := vs.IndexNodes(ctx, []*graph.Node{a, b, c}); err != nil {
		t.Fatal(err)
	}
	copy := *b
	copy.DocComment = "new beta"
	g.UpdateNode(ctx, &copy)
	g.DeleteNode(ctx, c.ID)
	added, removed, err := vs.ReconcileChanges(ctx, []*graph.Node{a, &copy}, []string{c.ID}, 1)
	if err != nil || added != 1 || removed != 1 {
		t.Fatalf("scoped reconcile: added=%d removed=%d err=%v", added, removed, err)
	}
	if _, ok := vs.Vector(c.ID); ok {
		t.Fatal("removed ID survived")
	}
	if e.callCount != 4 {
		t.Fatalf("embedded unchanged or unrelated nodes: %d", e.callCount)
	}
}

type configuredEmbedder struct {
	*mockEmbedder
	provider, model, instructions string
}

func (e configuredEmbedder) Name() string        { return e.provider }
func (e configuredEmbedder) ModelName() string   { return e.model }
func (e configuredEmbedder) EmbedConfig() string { return e.instructions }

func TestCacheSeparatesProviderModelDimensionsAndInstructions(t *testing.T) {
	ctx := context.Background()
	g := memstore.New()
	g.AddNode(ctx, &graph.Node{ID: "doc", Type: graph.NodeDocument, DocComment: "shared input"})
	p := NewMemoryPersistence()
	configs := []struct {
		provider, model, instructions string
		dims, want                    int
	}{{"p", "m", "", 8, 1}, {"p", "m", "", 16, 1}, {"p", "other", "", 8, 1}, {"other", "m", "", 8, 1}, {"p", "m", "new", 8, 1}, {"p", "m", "", 8, 0}}
	for _, c := range configs {
		e := configuredEmbedder{mockEmbedder: &mockEmbedder{dims: c.dims}, provider: c.provider, model: c.model, instructions: c.instructions}
		vs := New(g, e, p)
		if err := vs.Rebuild(ctx); err != nil {
			t.Fatal(err)
		}
		if e.callCount != c.want {
			t.Fatalf("config %+v embedded %d", c, e.callCount)
		}
	}
}
