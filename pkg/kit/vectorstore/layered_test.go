package vectorstore

import (
	"context"
	"fmt"
	"github.com/coder/hnsw"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
	"sync"
	"testing"
	"time"
)

func TestLayerSegmentsCacheMaskAndBound(t *testing.T) {
	ctx := context.Background()
	g := memstore.New()
	e := &countingEmbedder{}
	vs := newTestStore(t, g, e)
	for i := 0; i < 50; i++ {
		n := &graph.Node{ID: fmt.Sprint(i), Type: graph.NodeFunction, Name: "main", FilePath: fmt.Sprintf("%d.go", i), DocComment: "old"}
		if err := g.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		if err := vs.IndexNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	fresh := &graph.Node{ID: "0", Type: graph.NodeFunction, Name: "layer", FilePath: "0.go", DocComment: "changed"}
	seg, missing, err := vs.PrepareSegment(ctx, []*graph.Node{fresh})
	if err != nil || len(missing) != 1 || seg.Len() != 0 {
		t.Fatalf("cold segment %v %v", missing, err)
	}
	before := e.chunks
	mainLen := vs.Len()
	if _, err := vs.FillLayerCache(ctx, []*graph.Node{fresh}, 0); err != nil {
		t.Fatal(err)
	}
	if vs.Len() != mainLen {
		t.Fatal("layer modified main index")
	}
	seg, missing, err = vs.PrepareSegment(ctx, []*graph.Node{fresh})
	if err != nil || len(missing) != 0 || seg.Len() != 1 {
		t.Fatalf("warm segment %v %v", missing, err)
	}
	if e.chunks != before+1 {
		t.Fatal("unexpected embedding count")
	}
	if _, err := vs.FillLayerCache(ctx, []*graph.Node{fresh}, 0); err != nil {
		t.Fatal(err)
	}
	if e.chunks != before+1 {
		t.Fatal("identical layer text re-embedded")
	}
	view := memstore.New()
	if err := view.AddNode(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	owners := map[string]int{}
	for i := 0; i < 50; i++ {
		owners[fmt.Sprintf("%d.go", i)] = 0
	}
	hits, stats, err := vs.SearchLayered(ctx, "query", 2, view, []*ExactSegment{seg}, owners)
	if err != nil || len(hits) != 1 || hits[0].Node.Name != "layer" {
		t.Fatalf("hits %+v %v", hits, err)
	}
	if stats.MainCandidates > MaxLayerCandidates {
		t.Fatal("unbounded fetch")
	}
	// A view that moved after segment creation must never join stale vectors.
	fresh.DocComment = "changed again"
	if err := view.UpdateNode(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	hits, _, err = vs.SearchLayered(ctx, "query", 2, view, []*ExactSegment{seg}, owners)
	if err != nil || len(hits) != 0 {
		t.Fatalf("stale segment: %+v %v", hits, err)
	}
}

type coldLayerEmbedder struct {
	countingEmbedder
	entered, release chan struct{}
	entries          chan struct{}
	once             sync.Once
}

func (e *coldLayerEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.entries <- struct{}{}
	e.once.Do(func() { close(e.entered) })
	select {
	case <-e.release:
		return e.countingEmbedder.Embed(ctx, texts)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestLayerColdFillCoalescesWithoutBlockingQueries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	e := &coldLayerEmbedder{entered: make(chan struct{}), release: make(chan struct{}), entries: make(chan struct{}, 2)}
	g := memstore.New()
	vs := newTestStore(t, g, e)
	nodes := []*graph.Node{{ID: "same", Type: graph.NodeFunction, Name: "same", FilePath: "a.go", DocComment: "shared"}}
	first := make(chan error, 1)
	go func() { _, err := vs.FillLayerCache(ctx, nodes, 0); first <- err }()
	<-e.entered
	<-e.entries
	wait, stop := context.WithCancel(ctx)
	stop()
	if _, err := vs.FillLayerCache(wait, nodes, 0); err != context.Canceled {
		t.Fatalf("waiting fill cancellation: %v", err)
	}
	if _, _, err := vs.SearchLayered(ctx, "q", 1, g, nil, nil); err != nil {
		t.Fatal("query blocked by cache fill", err)
	}
	second := make(chan error, 1)
	go func() { _, err := vs.FillLayerCache(ctx, nodes, 0); second <- err }()
	duplicate := false
	select {
	case <-e.entries:
		duplicate = true
	case <-time.After(30 * time.Millisecond):
	}
	close(e.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if duplicate || e.chunks != 1 {
		t.Fatalf("cold text embedded %d times", e.chunks)
	}
}

type pointCountingGraph struct {
	graph.Store
	points int
}

func (g *pointCountingGraph) GetNode(ctx context.Context, id string) (*graph.Node, error) {
	g.points++
	return g.Store.GetNode(ctx, id)
}

func TestLayerAdaptiveFetchMasksBeforeHydrationAndReportsExhaustion(t *testing.T) {
	ctx := context.Background()
	g := memstore.New()
	e := &countingEmbedder{}
	vs := newTestStore(t, g, e)
	vs.meta = &VectorIndexMeta{Provider: e.Name(), Model: e.ModelName(), Dimensions: e.Dimensions(), TextVersion: testTextVersion}
	owners := map[string]int{}
	for i := 0; i < 100; i++ {
		id := fmt.Sprint(i)
		path := id + ".go"
		n := &graph.Node{ID: id, Type: graph.NodeFunction, FilePath: path, Name: id, DocComment: "text"}
		if err := g.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		key := chunkKey(id, 0)
		vs.idx.Add(hnsw.MakeNode(key, []float32{1, float32(i + 1), 0}))
		vs.p.PutChunk(key, ChunkEntry{NodeID: id, ChunkText: testText(n)})
		vs.chunkMeta[key] = ChunkMetadata{FilePath: path, TextHash: textHash(testText(n))}
		owners[path] = 0
	}
	counted := &pointCountingGraph{Store: g}
	hits, stats, err := vs.SearchLayered(ctx, "q", 1, counted, nil, owners)
	if err != nil || len(hits) != 0 || !stats.Exhausted || stats.MainCandidates != 32 || counted.points != 0 {
		t.Fatalf("bounded masking hits=%d stats=%+v points=%d err=%v", len(hits), stats, counted.points, err)
	}
	// The ninth candidate is visible: widening beyond the old 4x cap finds it.
	delete(owners, "91.go")
	hits, stats, err = vs.SearchLayered(ctx, "q", 1, counted, nil, owners)
	if err != nil || len(hits) != 1 || hits[0].Node.ID != "91" || stats.MainCandidates < 8 || stats.Exhausted {
		t.Fatalf("adaptive hits=%+v stats=%+v err=%v", hits, stats, err)
	}
}

func TestLayerSegmentPrecedenceAndReadOnlyMiss(t *testing.T) {
	ctx := context.Background()
	vs, g, _ := setupTestVectorStore(t)
	n := &graph.Node{ID: "same", Type: graph.NodeFunction, Name: "a", FilePath: "a.go", DocComment: "one"}
	if _, err := vs.FillLayerCache(ctx, []*graph.Node{n}, 0); err != nil {
		t.Fatal(err)
	}
	lower, _, err := vs.PrepareSegment(ctx, []*graph.Node{n})
	if err != nil {
		t.Fatal(err)
	}
	n.DocComment = "two"
	if _, err := vs.FillLayerCache(ctx, []*graph.Node{n}, 0); err != nil {
		t.Fatal(err)
	}
	upper, _, err := vs.PrepareSegment(ctx, []*graph.Node{n})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.AddNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	hits, _, err := vs.SearchLayered(ctx, "q", 10, g, []*ExactSegment{upper, lower}, map[string]int{"a.go": 0})
	if err != nil || len(hits) != 1 || hits[0].ChunkText != testText(n) {
		t.Fatalf("precedence %+v %v", hits, err)
	}
	vs.opts.readOnly = true
	n.DocComment = "uncached"
	_, miss, err := vs.PrepareSegment(ctx, []*graph.Node{n})
	if err != nil || len(miss) != 1 {
		t.Fatalf("read-only %v %v", miss, err)
	}
	if _, err := vs.FillLayerCache(ctx, []*graph.Node{n}, 0); err != ErrReadOnly {
		t.Fatalf("read-only fill %v", err)
	}
}

type configuredLayerEmbedder struct {
	*mockEmbedder
	model, config string
}

func (e *configuredLayerEmbedder) ModelName() string   { return e.model }
func (e *configuredLayerEmbedder) EmbedConfig() string { return e.config }

func TestLayerCacheIdentityAndNodeBudget(t *testing.T) {
	ctx := context.Background()
	g := memstore.New()
	p := NewMemoryPersistence()
	e := &configuredLayerEmbedder{mockEmbedder: &mockEmbedder{dims: 8}, model: "one", config: "instruction"}
	options := []Option{WithEmbeddable(graph.NodeFunction), WithEmbedText(testText, 1)}
	vs := New(g, e, p, options...)
	defer vs.Close()
	nodes := []*graph.Node{{ID: "a", Name: "a", Type: graph.NodeFunction, FilePath: "a.go", DocComment: "same"}, {ID: "b", Name: "b", Type: graph.NodeFunction, FilePath: "b.go", DocComment: "other"}}
	remaining, err := vs.FillLayerCache(ctx, nodes, 1)
	if err != nil || len(remaining) != 1 || remaining[0] != "b" {
		t.Fatalf("budget %v %v", remaining, err)
	}
	if remaining, err = vs.FillLayerCache(ctx, nodes, 1); err != nil || len(remaining) != 0 {
		t.Fatalf("budget resume %v %v", remaining, err)
	}
	before := e.callCount
	if _, err := vs.FillLayerCache(ctx, nodes, 1); err != nil || e.callCount != before {
		t.Fatal("warm cache spent budget", err)
	}
	for _, tc := range []struct {
		model, config string
		dims          int
	}{{"two", "instruction", 8}, {"one", "other", 8}, {"one", "instruction", 16}} {
		other := New(g, &configuredLayerEmbedder{mockEmbedder: &mockEmbedder{dims: tc.dims}, model: tc.model, config: tc.config}, p, options...)
		segment, missing, err := other.PrepareSegment(ctx, nodes)
		if err != nil || segment.Len() != 0 || len(missing) != 2 {
			t.Fatalf("identity %+v reused cache: %v %v", tc, missing, err)
		}
	}
}
