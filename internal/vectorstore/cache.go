package vectorstore

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/pkg/kit/embedding/ollama"
	"github.com/imyousuf/CodeEagle/pkg/kit/embedding/vertex"
)

const (
	// QueryCacheCapacity is the number of query embeddings kept in memory.
	// The key is provider, model and query, so two models never share a vector.
	QueryCacheCapacity = 2048

	// WarmPingEvery is how often a busy daemon refreshes a loaded Ollama model.
	WarmPingEvery = 4 * time.Minute
	// WarmIdle is how long after the last query the daemon keeps refreshing it.
	WarmIdle = 30 * time.Minute
	// WarmKeepAlive is sent on every Ollama embed so the model stays loaded.
	WarmKeepAlive = 30 * time.Minute

	warmUpQuery = "code"
)

// QueryCache is an LRU of query embeddings. Concurrent misses for one key
// share a single embed. A nil cache stores nothing.
type QueryCache struct {
	mu       sync.Mutex
	max      int
	ord      *list.List
	idx      map[embedCacheKey]*list.Element
	inflight map[embedCacheKey]*embedFlight
}

type embedCacheKey struct {
	provider string
	model    string
	query    string
}

type cacheItem struct {
	key embedCacheKey
	vec []float32
}

// embedFlight is one in-progress embed shared by concurrent callers of the
// same key, so a cold query does not stampede the model.
type embedFlight struct {
	done chan struct{}
	vec  []float32
	err  error
}

// NewQueryCache returns an LRU that keeps capacity entries. A non-positive
// capacity uses QueryCacheCapacity.
func NewQueryCache(capacity int) *QueryCache {
	if capacity < 1 {
		capacity = QueryCacheCapacity
	}
	return &QueryCache{
		max:      capacity,
		ord:      list.New(),
		idx:      make(map[embedCacheKey]*list.Element, capacity),
		inflight: make(map[embedCacheKey]*embedFlight),
	}
}

var sharedQueryCache = NewQueryCache(QueryCacheCapacity)

// modelWarmup is set by the worker before it opens a vector handle. One-shot
// commands leave it false so they do not pay a warm-up embed on the way out.
var modelWarmup atomic.Bool

// EnableModelWarmup arms warm-up for Ollama providers wrapped after the call.
// The worker turns it on at process start, before DetectProvider runs.
func EnableModelWarmup() { modelWarmup.Store(true) }

// NewCachingOllama is the daemon's Ollama provider: keep the model loaded for
// half an hour, and reuse query embeddings from the shared LRU.
func NewCachingOllama(cfg embedding.Config) (embedding.Provider, error) {
	p, err := ollama.New(cfg, ollama.WithKeepAlive(WarmKeepAlive))
	if err != nil {
		return nil, err
	}
	return CacheQueries(p), nil
}

// NewCachingVertex is the daemon's Vertex provider with the same query LRU.
// Vertex has no keep-alive option; only Ollama is warmed.
func NewCachingVertex(cfg embedding.Config) (embedding.Provider, error) {
	p, err := vertex.New(cfg)
	if err != nil {
		return nil, err
	}
	return CacheQueries(p), nil
}

// CacheQueries wraps p with the process-wide query LRU. Embed is unchanged,
// so document indexing still uses the durable chunk cache. A nil provider
// stays nil.
func CacheQueries(p embedding.Provider) embedding.Provider {
	w := wrapQueryCache(p, sharedQueryCache)
	if w == nil {
		return nil
	}
	if modelWarmup.Load() {
		w.Warm()
	}
	return w
}

// WrapQueryCache caches p's query embeddings in cache. Tests pass a small
// cache; the daemon uses CacheQueries.
func WrapQueryCache(p embedding.Provider, cache *QueryCache) embedding.Provider {
	w := wrapQueryCache(p, cache)
	if w == nil {
		return nil
	}
	return w
}

func wrapQueryCache(p embedding.Provider, cache *QueryCache) *queryEmbedder {
	if p == nil {
		return nil
	}
	if cache == nil {
		cache = sharedQueryCache
	}
	w := &queryEmbedder{
		Provider: p,
		cache:    cache,
		every:    WarmPingEvery,
		idle:     WarmIdle,
		now:      time.Now,
	}
	w.ping = w.defaultPing
	return w
}

// Warm asks the daemon's vector handle to load its Ollama model and to ping
// it while queries are arriving. Other providers, and a nil store, do nothing.
func Warm(vs *VectorStore) {
	if vs == nil || vs.Store == nil {
		return
	}
	w, ok := vs.Embedder().(*queryEmbedder)
	if !ok || w == nil {
		return
	}
	w.Warm()
}

// queryEmbedder reuses EmbedQuery results. Name, model and dimensions stay
// the inner provider's, so a cached handle does not look like a new model.
type queryEmbedder struct {
	embedding.Provider
	cache     *QueryCache
	served    atomic.Int64
	once      sync.Once
	stop      context.CancelFunc
	every     time.Duration
	idle      time.Duration
	now       func() time.Time
	ping      func(context.Context) error
	afterTick func()
}

var _ embedding.Provider = (*queryEmbedder)(nil)

func (w *queryEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := embedCacheKey{provider: w.Name(), model: w.ModelName(), query: text}
	vec, hit, flight, leader := w.cache.begin(key)
	if hit {
		w.markServed()
		return vec, nil
	}
	if !leader {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-flight.done:
			if flight.err != nil {
				return nil, flight.err
			}
			w.markServed()
			return cloneVec(flight.vec), nil
		}
	}
	vec, err := w.Provider.EmbedQuery(ctx, text)
	w.cache.finish(key, flight, vec, err)
	if err != nil {
		return nil, err
	}
	w.markServed()
	return cloneVec(vec), nil
}

// EmbedConfig forwards a fingerprint when the inner provider has one, and
// reports none otherwise. The wrapper must not invent a fingerprint: an
// empty change would rebuild the index.
func (w *queryEmbedder) EmbedConfig() string {
	type fingerprinter interface{ EmbedConfig() string }
	if f, ok := w.Provider.(fingerprinter); ok {
		return f.EmbedConfig()
	}
	return ""
}

// Warm loads the Ollama model once, then pings it every WarmPingEvery while
// a query has been served inside WarmIdle. The loop does not refresh that
// idle window itself, so a quiet daemon lets the model unload.
func (w *queryEmbedder) Warm() {
	if w == nil || w.Provider == nil || w.Name() != ollama.Name {
		return
	}
	w.once.Do(func() {
		if w.ping == nil {
			w.ping = w.defaultPing
		}
		ctx, cancel := context.WithCancel(context.Background())
		w.stop = cancel
		go w.runWarm(ctx, nil)
	})
}

func (w *queryEmbedder) defaultPing(ctx context.Context) error {
	err := ollama.WarmUp(ctx, w.Provider)
	if err == nil || w.Name() == ollama.Name {
		return err
	}
	_, err = w.Provider.EmbedQuery(ctx, warmUpQuery)
	return err
}

func (w *queryEmbedder) runWarm(ctx context.Context, ticks <-chan time.Time) {
	if w.ping != nil {
		warmCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_ = w.ping(warmCtx)
		cancel()
	}
	var stopTicker func()
	if ticks == nil {
		ticker := time.NewTicker(w.interval())
		stopTicker = ticker.Stop
		ticks = ticker.C
	}
	if stopTicker != nil {
		defer stopTicker()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
			if shouldPing(w.lastServed(), w.clock(), w.idleFor()) && w.ping != nil {
				pingCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				_ = w.ping(pingCtx)
				cancel()
			}
			if w.afterTick != nil {
				w.afterTick()
			}
		}
	}
}

func (w *queryEmbedder) interval() time.Duration {
	if w.every > 0 {
		return w.every
	}
	return WarmPingEvery
}

func (w *queryEmbedder) idleFor() time.Duration {
	if w.idle > 0 {
		return w.idle
	}
	return WarmIdle
}

func (w *queryEmbedder) clock() time.Time {
	if w.now == nil {
		return time.Now()
	}
	return w.now()
}

func (w *queryEmbedder) markServed() {
	w.served.Store(w.clock().UnixNano())
}

func (w *queryEmbedder) lastServed() time.Time {
	ns := w.served.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func shouldPing(last, now time.Time, idle time.Duration) bool {
	return !last.IsZero() && !now.Before(last) && now.Sub(last) <= idle
}

func (c *QueryCache) begin(key embedCacheKey) (vec []float32, hit bool, flight *embedFlight, leader bool) {
	if c == nil {
		return nil, false, &embedFlight{done: make(chan struct{})}, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.idx[key]; ok {
		c.ord.MoveToFront(el)
		return cloneVec(el.Value.(*cacheItem).vec), true, nil, false
	}
	if flight, ok := c.inflight[key]; ok {
		return nil, false, flight, false
	}
	flight = &embedFlight{done: make(chan struct{})}
	c.inflight[key] = flight
	return nil, false, flight, true
}

func (c *QueryCache) finish(key embedCacheKey, flight *embedFlight, vec []float32, err error) {
	if c == nil {
		if flight != nil {
			flight.vec, flight.err = cloneVec(vec), err
			close(flight.done)
		}
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.putLocked(key, vec)
	}
	if flight != nil {
		flight.vec, flight.err = cloneVec(vec), err
		delete(c.inflight, key)
		close(flight.done)
	}
}

func (c *QueryCache) putLocked(key embedCacheKey, vec []float32) {
	if el, ok := c.idx[key]; ok {
		el.Value.(*cacheItem).vec = cloneVec(vec)
		c.ord.MoveToFront(el)
		return
	}
	for c.ord.Len() >= c.max {
		back := c.ord.Back()
		if back == nil {
			break
		}
		c.ord.Remove(back)
		delete(c.idx, back.Value.(*cacheItem).key)
	}
	item := &cacheItem{key: key, vec: cloneVec(vec)}
	c.idx[key] = c.ord.PushFront(item)
}

func cloneVec(v []float32) []float32 {
	if v == nil {
		return nil
	}
	out := make([]float32, len(v))
	copy(out, v)
	return out
}
