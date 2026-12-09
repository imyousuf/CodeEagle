package vectorstore

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
)

type saveCounter struct {
	Persistence
	saves int
}

func (p *saveCounter) CreateIndex() (io.WriteCloser, error) {
	p.saves++
	return p.Persistence.CreateIndex()
}

func TestUnchangedTextDoesNotEmbedOrSave(t *testing.T) {
	ctx := context.Background()
	g := memstore.New()
	n := &graph.Node{ID: "doc", Type: graph.NodeDocument, Name: "note", DocComment: "same text"}
	g.AddNode(ctx, n)
	e := &mockEmbedder{dims: 32}
	p := &saveCounter{Persistence: NewMemoryPersistence()}
	vs := New(g, e, p)
	if err := vs.IndexNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := vs.Save(); err != nil {
		t.Fatal(err)
	}
	calls, saves := e.callCount, p.saves
	if err := vs.IndexNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := vs.Save(); err != nil {
		t.Fatal(err)
	}
	if e.callCount != calls || p.saves != saves {
		t.Fatalf("unchanged text embedded/saved again: calls %d->%d saves %d->%d", calls, e.callCount, saves, p.saves)
	}
}

type gatedEmbedder struct {
	*mockEmbedder
	started chan struct{}
	release chan struct{}
	block   atomic.Bool
}

func (e *gatedEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if e.block.Load() {
		close(e.started)
		select {
		case <-e.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return e.mockEmbedder.Embed(ctx, texts)
}

func TestSingleNodeEmbeddingDoesNotBlockReadersOrPublishStaleText(t *testing.T) {
	ctx := context.Background()
	g := memstore.New()
	n := &graph.Node{ID: "doc", Type: graph.NodeDocument, Name: "note", DocComment: "original"}
	g.AddNode(ctx, n)
	e := &gatedEmbedder{mockEmbedder: &mockEmbedder{dims: 32}, started: make(chan struct{}), release: make(chan struct{})}
	vs := New(g, e, NewMemoryPersistence())
	e.block.Store(true)
	finished := make(chan error, 1)
	go func() { finished <- vs.IndexNode(ctx, n) }()
	<-e.started
	read := make(chan int, 1)
	go func() { read <- vs.Len() }()
	select {
	case <-read:
	case <-time.After(time.Second):
		close(e.release)
		<-finished
		t.Fatal("embedding held store lock")
	}
	updated := *n
	updated.DocComment = "newer text"
	g.UpdateNode(ctx, &updated)
	close(e.release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if vs.Len() != 0 {
		t.Fatal("published obsolete text after the graph changed")
	}
}

func TestFailedEmbeddingKeepsPreviousVectors(t *testing.T) {
	ctx := context.Background()
	g := memstore.New()
	n := &graph.Node{ID: "doc", Type: graph.NodeDocument, DocComment: "original"}
	g.AddNode(ctx, n)
	e := &errorSwitch{mockEmbedder: &mockEmbedder{dims: 32}}
	vs := New(g, e, NewMemoryPersistence())
	if err := vs.IndexNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	updated := *n
	updated.DocComment = "replacement"
	g.UpdateNode(ctx, &updated)
	e.fail = true
	if err := vs.IndexNode(ctx, &updated); err == nil {
		t.Fatal("expected embedding failure")
	}
	if vs.Len() != 1 {
		t.Fatal("failed embedding evicted the old vector")
	}
}

type errorSwitch struct {
	*mockEmbedder
	fail bool
}

func (e *errorSwitch) Embed(ctx context.Context, s []string) ([][]float32, error) {
	if e.fail {
		return nil, errors.New("offline")
	}
	return e.mockEmbedder.Embed(ctx, s)
}

func TestEmbeddingCacheSurvivesRebuild(t *testing.T) {
	ctx := context.Background()
	g := memstore.New()
	n := &graph.Node{ID: "doc", Type: graph.NodeDocument, DocComment: "reusable text"}
	g.AddNode(ctx, n)
	e := &mockEmbedder{dims: 32}
	vs := New(g, e, NewMemoryPersistence())
	if err := vs.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	calls := e.callCount
	if err := vs.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if e.callCount != calls {
		t.Fatalf("rebuild embedded cached text: %d -> %d", calls, e.callCount)
	}
}

func TestLateEmbeddingCannotOverwriteNewerPublication(t *testing.T) {
	ctx := context.Background()
	g := memstore.New()
	old := &graph.Node{ID: "doc", Type: graph.NodeDocument, DocComment: "obsolete text"}
	g.AddNode(ctx, old)
	e := &gatedEmbedder{mockEmbedder: &mockEmbedder{dims: 32}, started: make(chan struct{}), release: make(chan struct{})}
	e.block.Store(true)
	vs := New(g, e, NewMemoryPersistence())
	done := make(chan error, 1)
	go func() { done <- vs.IndexNode(ctx, old) }()
	<-e.started
	newer := *old
	newer.DocComment = "newer text"
	g.UpdateNode(ctx, &newer)
	e.block.Store(false)
	if err := vs.IndexNode(ctx, &newer); err != nil {
		close(e.release)
		<-done
		t.Fatal(err)
	}
	close(e.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	text, err := vs.p.ChunkText(chunkKey(old.ID, 0))
	if err != nil || text != "newer text" {
		t.Fatalf("obsolete response published: %q %v", text, err)
	}
}
