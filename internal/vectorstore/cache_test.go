package vectorstore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/embedding"
)

type stubEmbedder struct {
	name, model string
	dims        int
	err         error
	vec         []float32
	delay       time.Duration
	queryCalls  atomic.Int32
	embedCalls  atomic.Int32
}

func (s *stubEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	s.embedCalls.Add(1)
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{float32(len(texts[i])), 1, 0}
	}
	return out, nil
}

func (s *stubEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	s.queryCalls.Add(1)
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	if s.vec != nil {
		return append([]float32(nil), s.vec...), nil
	}
	return []float32{float32(len(text)), 1, 0}, nil
}

func (s *stubEmbedder) wait(ctx context.Context) error {
	if s.delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *stubEmbedder) Dimensions() int   { return s.dims }
func (s *stubEmbedder) Name() string      { return s.name }
func (s *stubEmbedder) ModelName() string { return s.model }

func TestQueryCacheKeyAndBound(t *testing.T) {
	if QueryCacheCapacity != 2048 || sharedQueryCache.max != QueryCacheCapacity {
		t.Fatalf("shared capacity = %d, want %d", sharedQueryCache.max, QueryCacheCapacity)
	}
	ctx := context.Background()
	cache := NewQueryCache(8)
	ollamaA := &stubEmbedder{name: "ollama", model: "model-a", dims: 3, vec: []float32{1}}
	ollamaB := &stubEmbedder{name: "ollama", model: "model-b", dims: 3, vec: []float32{2}}
	vertex := &stubEmbedder{name: "vertex-ai", model: "model-a", dims: 3, vec: []float32{3}}
	a := WrapQueryCache(ollamaA, cache)
	b := WrapQueryCache(ollamaB, cache)
	v := WrapQueryCache(vertex, cache)
	if a.Name() != "ollama" || a.ModelName() != "model-a" || a.Dimensions() != 3 {
		t.Fatalf("identity = %s/%s/%d", a.Name(), a.ModelName(), a.Dimensions())
	}
	for _, call := range []struct {
		p    embedding.Provider
		text string
	}{
		{a, "auth"},
		{a, "auth"},
		{a, "retry"},
		{b, "auth"},
		{v, "auth"},
	} {
		if _, err := call.p.EmbedQuery(ctx, call.text); err != nil {
			t.Fatal(err)
		}
	}
	if ollamaA.queryCalls.Load() != 2 || ollamaB.queryCalls.Load() != 1 || vertex.queryCalls.Load() != 1 {
		t.Fatalf("calls ollama-a=%d ollama-b=%d vertex=%d", ollamaA.queryCalls.Load(), ollamaB.queryCalls.Load(), vertex.queryCalls.Load())
	}

	// A refreshed entry stays. The least recently used entry is the one dropped.
	bounded := &stubEmbedder{name: "ollama", model: "m", vec: []float32{1}}
	p := WrapQueryCache(bounded, NewQueryCache(2))
	for _, text := range []string{"a", "b", "a", "c"} {
		if _, err := p.EmbedQuery(ctx, text); err != nil {
			t.Fatal(err)
		}
	}
	before := bounded.queryCalls.Load()
	// Hits first: a miss inserts and would evict the other resident entry.
	for _, text := range []string{"a", "c", "b"} {
		if _, err := p.EmbedQuery(ctx, text); err != nil {
			t.Fatal(err)
		}
	}
	if got := bounded.queryCalls.Load(); got != before+1 {
		t.Fatalf("eviction calls = %d, want %d", got, before+1)
	}
}

func TestQueryCacheMissesErrorsAndCancelledCalls(t *testing.T) {
	ctx := context.Background()
	s := &stubEmbedder{name: "ollama", model: "m", err: errors.New("down")}
	p := WrapQueryCache(s, NewQueryCache(4))
	if _, err := p.EmbedQuery(ctx, "q"); err == nil || err.Error() != "down" {
		t.Fatalf("error = %v", err)
	}
	s.err = nil
	if _, err := p.EmbedQuery(ctx, "q"); err != nil {
		t.Fatal(err)
	}
	if s.queryCalls.Load() != 2 {
		t.Fatalf("failed embed was cached: calls=%d", s.queryCalls.Load())
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.EmbedQuery(cancelled, "other"); err == nil {
		t.Fatal("cancelled context embedded")
	}
	if s.queryCalls.Load() != 2 {
		t.Fatal("cancelled context called the model")
	}
}

func TestQueryCacheDoesNotAliasOrCacheDocuments(t *testing.T) {
	ctx := context.Background()
	s := &stubEmbedder{name: "ollama", model: "m", vec: []float32{4, 5, 6}}
	p := WrapQueryCache(s, NewQueryCache(4))
	first, err := p.EmbedQuery(ctx, "q")
	if err != nil {
		t.Fatal(err)
	}
	first[0] = 99
	second, err := p.EmbedQuery(ctx, "q")
	if err != nil {
		t.Fatal(err)
	}
	if second[0] != 4 || s.queryCalls.Load() != 1 {
		t.Fatalf("second = %v calls=%d", second, s.queryCalls.Load())
	}
	if _, err := p.Embed(ctx, []string{"doc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Embed(ctx, []string{"doc"}); err != nil {
		t.Fatal(err)
	}
	if s.embedCalls.Load() != 2 {
		t.Fatalf("document embeds = %d, want 2", s.embedCalls.Load())
	}
}

func TestCachedEmbedQueryUnder120ms(t *testing.T) {
	s := &stubEmbedder{name: "ollama", model: "m", delay: 200 * time.Millisecond, vec: []float32{1}}
	p := WrapQueryCache(s, NewQueryCache(4))
	ctx := context.Background()
	started := time.Now()
	if _, err := p.EmbedQuery(ctx, "where is auth"); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) < 200*time.Millisecond {
		t.Fatal("first query did not wait on the model")
	}
	started = time.Now()
	if _, err := p.EmbedQuery(ctx, "where is auth"); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 120*time.Millisecond {
		t.Fatalf("cached query took %s, want <= 120ms", elapsed)
	}
	if s.queryCalls.Load() != 1 {
		t.Fatalf("cached query called the model %d times", s.queryCalls.Load())
	}
}

func TestQueryCacheSingleflight(t *testing.T) {
	s := &stubEmbedder{name: "ollama", model: "m", delay: 40 * time.Millisecond, vec: []float32{7, 8}}
	p := WrapQueryCache(s, NewQueryCache(4))
	var wg sync.WaitGroup
	errc := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vec, err := p.EmbedQuery(context.Background(), "same")
			if err != nil || len(vec) != 2 || vec[0] != 7 {
				errc <- errors.New("bad result")
			}
		}()
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Fatal(err)
	}
	if s.queryCalls.Load() != 1 {
		t.Fatalf("concurrent misses called the model %d times", s.queryCalls.Load())
	}
}

func TestShouldPingOnlyWhileQueriesAreRecent(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	if shouldPing(time.Time{}, now, WarmIdle) {
		t.Fatal("pinged before any query")
	}
	if !shouldPing(now.Add(-WarmIdle), now, WarmIdle) {
		t.Fatal("a query exactly WarmIdle ago should still ping")
	}
	if shouldPing(now.Add(-WarmIdle-time.Nanosecond), now, WarmIdle) {
		t.Fatal("pinged after the idle window")
	}
	if WarmPingEvery != 4*time.Minute || WarmIdle != 30*time.Minute || WarmKeepAlive != 30*time.Minute {
		t.Fatalf("warm intervals ping=%s idle=%s keep=%s", WarmPingEvery, WarmIdle, WarmKeepAlive)
	}
}

func TestWarmLoopPingsWhileAQueryIsRecent(t *testing.T) {
	pings := make(chan struct{}, 4)
	saw := make(chan struct{}, 1)
	base := time.Unix(1_700_000_000, 0)
	now := base
	w := &queryEmbedder{
		idle: time.Minute,
		now:  func() time.Time { return now },
		ping: func(context.Context) error {
			pings <- struct{}{}
			return nil
		},
		afterTick: func() { saw <- struct{}{} },
	}
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		w.runWarm(ctx, ticks)
		close(done)
	}()
	select {
	case <-pings:
	case <-time.After(time.Second):
		t.Fatal("startup did not warm the model")
	}
	ticks <- now
	select {
	case <-saw:
	case <-time.After(time.Second):
		t.Fatal("tick was not observed")
	}
	select {
	case <-pings:
		t.Fatal("pinged before any query")
	default:
	}
	w.served.Store(base.UnixNano())
	now = base.Add(30 * time.Second)
	ticks <- now
	select {
	case <-pings:
	case <-time.After(time.Second):
		t.Fatal("no ping while the last query was recent")
	}
	<-saw
	now = base.Add(2 * time.Minute)
	ticks <- now
	<-saw
	select {
	case <-pings:
		t.Fatal("pinged after the idle window")
	default:
	}
	cancel()
	<-done
}

func TestWarmStartsOnceForOllama(t *testing.T) {
	var n atomic.Int32
	w := &queryEmbedder{
		Provider: &stubEmbedder{name: "ollama", model: "m"},
		every:    time.Hour,
		idle:     time.Minute,
		now:      time.Now,
		ping: func(context.Context) error {
			n.Add(1)
			return nil
		},
	}
	w.Warm()
	w.Warm()
	deadline := time.Now().Add(time.Second)
	for n.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n.Load() != 1 {
		t.Fatalf("warm calls = %d, want 1", n.Load())
	}
	if w.stop != nil {
		w.stop()
	}
	other := &queryEmbedder{
		Provider: &stubEmbedder{name: "vertex-ai", model: "m"},
		ping: func(context.Context) error {
			t.Fatal("vertex was warmed")
			return nil
		},
	}
	other.Warm()
}

func TestOllamaQueryCacheKeepsModelAndSkipsRepeat(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"embeddings":[[1,2,3]]}`)
	}))
	t.Cleanup(srv.Close)
	p, err := NewCachingOllama(embedding.Config{OllamaBaseURL: srv.URL, Model: "nomic-test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := p.EmbedQuery(ctx, "where is auth"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.EmbedQuery(ctx, "where is auth"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("requests = %d, want 1: %v", len(bodies), bodies)
	}
	if !strings.Contains(bodies[0], `"keep_alive":"30m0s"`) {
		t.Fatalf("body = %s, want keep_alive 30m0s", bodies[0])
	}
	if !strings.Contains(bodies[0], `search_query: where is auth`) {
		t.Fatalf("body = %s, want the query prefix", bodies[0])
	}
}

func TestCachingVertexKeepsProviderErrors(t *testing.T) {
	_, err := NewCachingVertex(embedding.Config{})
	if err == nil || err.Error() != "vertex-ai embedding requires project" {
		t.Fatalf("error = %v", err)
	}
	if CacheQueries(nil) != nil || WrapQueryCache(nil, nil) != nil {
		t.Fatal("nil provider was wrapped")
	}
}

func TestCacheQueriesUsesSharedLRU(t *testing.T) {
	p := CacheQueries(&stubEmbedder{name: "ollama", model: "m", dims: 8})
	w, ok := p.(*queryEmbedder)
	if !ok || w.cache != sharedQueryCache || w.cache.max != 2048 {
		t.Fatalf("wrapper = %T cache=%v", p, w)
	}
}
