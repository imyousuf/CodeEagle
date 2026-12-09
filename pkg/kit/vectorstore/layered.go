package vectorstore

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"sort"

	"github.com/coder/hnsw"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// ChunkMetadata is additive to the legacy chunk JSON and HNSW bytes.
type ChunkMetadata struct {
	FilePath string `json:"file_path"`
	TextHash string `json:"text_hash"`
}
type MetadataPersistence interface {
	EachChunkMetadata(func(string, ChunkMetadata)) error
}

// MaxLayerCandidates caps main's adaptive HNSW fetch. Layer exact search is
// independent of main's size. Exhaustion is returned explicitly to callers.
const MaxLayerCandidates = 4096

type LayerSearchStats struct {
	MainCandidates int
	Exhausted      bool
}

// A layered request never repairs (and scans) all of main on the query path.
func (vs *Store) boundedMainSearch(q []float32, k int) (out []hnsw.Node[string], err error) {
	defer func() {
		if recover() != nil {
			out = nil
			err = fmt.Errorf("main vector index needs a background rebuild")
		}
	}()
	previous := vs.idx.EfSearch
	vs.idx.EfSearch = max(previous, k)
	defer func() { vs.idx.EfSearch = previous }()
	return vs.idx.Search(q, k), nil
}

type segmentChunk struct {
	id, path, text, hash string
	index                int
	vector               []float32
	norm                 float64
}

// ExactSegment owns immutable vectors and text. It is safe across snapshots.
type ExactSegment struct {
	chunks     []segmentChunk
	identity   string
	dimensions int
}

func (s *ExactSegment) Len() int {
	if s == nil {
		return 0
	}
	return len(s.chunks)
}
func (vs *Store) CacheRevision() uint64 {
	vs.mu.RLock()
	defer vs.mu.RUnlock()
	return vs.cacheRevision
}
func (vs *Store) cacheIdentity() (string, int) {
	b, _ := json.Marshal([]string{vs.embedder.Name(), vs.embedder.ModelName(), vs.embedConfig()})
	return string(b), vs.embedder.Dimensions()
}
func chunkHash(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

// EmbeddingHashes identifies the configured chunks without running a model.
func (vs *Store) EmbeddingHashes(nodes []*graph.Node) []string {
	var out []string
	for _, n := range nodes {
		if !vs.IsEmbeddable(n.Type) {
			continue
		}
		text := vs.opts.embedText(n)
		if text == "" {
			continue
		}
		for _, c := range Chunk(text, vs.opts.chunk) {
			out = append(out, chunkHash(c))
		}
	}
	return out
}
func norm(v []float32) float64 {
	var n float64
	for _, x := range v {
		n += float64(x) * float64(x)
	}
	return math.Sqrt(n)
}
func similarity(q, v []float32, qn, vn float64) float64 {
	if qn == 0 || vn == 0 {
		return 0
	}
	var dot float64
	for i, x := range v {
		dot += float64(x) * float64(q[i])
	}
	return dot / (qn * vn)
}

// PrepareSegment only reads the embedding cache. A node is included only when
// all its chunks are present and valid; partial nodes remain pending.
func (vs *Store) PrepareSegment(ctx context.Context, nodes []*graph.Node) (*ExactSegment, []string, error) {
	vs.mu.RLock()
	defer vs.mu.RUnlock()
	if vs.embedder == nil {
		return nil, nil, fmt.Errorf("no embedding provider")
	}
	identity, dims := vs.cacheIdentity()
	s := &ExactSegment{identity: identity, dimensions: dims}
	cache, _ := vs.p.(EmbeddingCache)
	var missing []string
	for _, n := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if !vs.IsEmbeddable(n.Type) {
			continue
		}
		text := vs.opts.embedText(n)
		if text == "" {
			continue
		}
		var chunks []segmentChunk
		complete := true
		for i, t := range Chunk(text, vs.opts.chunk) {
			if cache == nil {
				complete = false
				break
			}
			v, err := cache.CachedEmbedding(identity, dims, chunkHash(t))
			if errors.Is(err, fs.ErrNotExist) {
				complete = false
				break
			}
			if err != nil {
				return nil, nil, err
			}
			if !validVector(v, dims) {
				complete = false
				break
			}
			chunks = append(chunks, segmentChunk{id: n.ID, path: n.FilePath, text: t, hash: textHash(text), index: i, vector: v, norm: norm(v)})
		}
		if complete {
			s.chunks = append(s.chunks, chunks...)
		} else {
			missing = append(missing, n.ID)
		}
	}
	return s, missing, nil
}

// FillLayerCache is background-only. It never writes chunks, text hashes,
// metadata or main's HNSW. Outputs remain usable if a layer moves mid-call:
// its next segment will select only cache entries for its new exact text.
func (vs *Store) FillLayerCache(ctx context.Context, nodes []*graph.Node, limit int) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	vs.mu.RLock()
	err := vs.writableLocked()
	vs.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if vs.embedder == nil {
		return nil, fmt.Errorf("no embedding provider")
	}
	// Serialize cold layer fills, not reads or main-index publication. A
	// waiter rechecks the durable cache after the earlier fill completes.
	select {
	case vs.layerFill <- struct{}{}:
		defer func() { <-vs.layerFill }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	identity, dims := vs.cacheIdentity()
	var pending []string
	var texts, hashes []string
	seen := map[string]bool{}
	used := 0
	flush := func() error {
		if len(texts) == 0 {
			return nil
		}
		vectors, e := vs.embedder.Embed(ctx, texts)
		if e != nil {
			return e
		}
		if len(vectors) != len(texts) {
			return fmt.Errorf("layer embedding count mismatch")
		}
		for _, v := range vectors {
			if !validVector(v, dims) {
				return fmt.Errorf("invalid layer embedding")
			}
		}
		vs.mu.Lock()
		defer vs.mu.Unlock()
		if e := vs.writableLocked(); e != nil {
			return e
		}
		cache, ok := vs.p.(EmbeddingCache)
		if !ok {
			return fmt.Errorf("embedding cache unsupported")
		}
		for i, h := range hashes {
			if e := cache.CacheEmbedding(identity, dims, h, vectors[i]); e != nil {
				return e
			}
		}
		vs.cacheRevision++
		texts = nil
		hashes = nil
		return nil
	}
	for _, n := range nodes {
		if e := ctx.Err(); e != nil {
			return pending, e
		}
		if !vs.IsEmbeddable(n.Type) || vs.opts.embedText(n) == "" {
			continue
		}
		_, miss, e := vs.PrepareSegment(ctx, []*graph.Node{n})
		if e != nil {
			return pending, e
		}
		if len(miss) == 0 {
			continue
		}
		if limit > 0 && used >= limit {
			pending = append(pending, n.ID)
			continue
		}
		used++
		for _, text := range Chunk(vs.opts.embedText(n), vs.opts.chunk) {
			h := chunkHash(text)
			if seen[h] {
				continue
			}
			seen[h] = true
			vs.mu.RLock()
			cache, ok := vs.p.(EmbeddingCache)
			var v []float32
			var ce error
			if ok {
				v, ce = cache.CachedEmbedding(identity, dims, h)
			}
			vs.mu.RUnlock()
			if ok && ce == nil && validVector(v, dims) {
				continue
			}
			if ce != nil && !errors.Is(ce, fs.ErrNotExist) {
				return pending, ce
			}
			texts = append(texts, text)
			hashes = append(hashes, h)
			if len(texts) == EmbedBatchSize {
				if e := flush(); e != nil {
					return pending, e
				}
			}
		}
	}
	return pending, flush()
}

type rankedChunk struct {
	chunk segmentChunk
	score float64
}
type chunkHeap []rankedChunk

func (h chunkHeap) Len() int { return len(h) }
func better(a, b rankedChunk) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if a.chunk.id != b.chunk.id {
		return a.chunk.id < b.chunk.id
	}
	return a.chunk.index < b.chunk.index
}
func (h chunkHeap) Less(i, j int) bool { return better(h[j], h[i]) }
func (h chunkHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *chunkHeap) Push(v any)        { *h = append(*h, v.(rankedChunk)) }
func (h *chunkHeap) Pop() any          { v := (*h)[len(*h)-1]; *h = (*h)[:len(*h)-1]; return v }

// SearchLayered embeds once, exactly scores visible layer chunks, then merges
// bounded main candidates. owners gives each touched path's top layer rank,
// including tombstones. Full nodes are fetched through the caller's snapshot.
func (vs *Store) SearchLayered(ctx context.Context, query string, k int, view graph.Store, segments []*ExactSegment, owners map[string]int) ([]SearchResult, LayerSearchStats, error) {
	var stats LayerSearchStats
	if k <= 0 {
		return nil, stats, nil
	}
	k = min(k, MaxLayerCandidates)
	if vs.embedder == nil {
		return nil, stats, fmt.Errorf("no embedding provider")
	}
	q, err := vs.embedder.EmbedQuery(ctx, query)
	if err != nil {
		return nil, stats, err
	}
	identity, dims := vs.cacheIdentity()
	if !validVector(q, dims) {
		return nil, stats, fmt.Errorf("invalid query vector")
	}
	qn := norm(q)
	mainCurrent := !vs.NeedsReindex()
	best := &chunkHeap{}
	heap.Init(best)
	offer := func(c segmentChunk, score float64) {
		r := rankedChunk{c, score}
		if best.Len() < k {
			heap.Push(best, r)
		} else if better(r, (*best)[0]) {
			heap.Pop(best)
			heap.Push(best, r)
		}
	}
	for rank, s := range segments {
		if s == nil || s.identity != identity || s.dimensions != dims {
			continue
		}
		for i, c := range s.chunks {
			if i%256 == 0 {
				if e := ctx.Err(); e != nil {
					return nil, stats, e
				}
			}
			if owner, ok := owners[c.path]; !ok || owner != rank {
				continue
			}
			offer(c, similarity(q, c.vector, qn, c.norm))
		}
	}
	vs.mu.Lock()
	defer vs.mu.Unlock()
	capN := min(MaxLayerCandidates, max(k, 32*k), vs.idx.Len())
	if !mainCurrent {
		capN = 0
	}
	fetch := min(capN, max(k, 2*k))
	seen := map[string]bool{}
	accepted := 0
	for fetch > 0 {
		if e := ctx.Err(); e != nil {
			return nil, stats, e
		}
		candidates, err := vs.boundedMainSearch(q, fetch)
		if err != nil {
			stats.Exhausted = true
			return nil, stats, err
		}
		stats.MainCandidates = fetch
		for _, candidate := range candidates {
			if len(candidate.Value) != dims {
				continue
			}
			if seen[candidate.Key] {
				continue
			}
			seen[candidate.Key] = true
			id, index := parseChunkKey(candidate.Key)
			m, known := vs.chunkMeta[candidate.Key]
			if known {
				if _, masked := owners[m.FilePath]; masked {
					continue
				}
			}
			n, e := view.GetNode(ctx, id)
			if e != nil {
				continue
			}
			if _, masked := owners[n.FilePath]; masked {
				continue
			}
			hash := m.TextHash
			if !known {
				hash, e = vs.nodeHashLocked(id)
				if e != nil {
					return nil, stats, e
				}
			}
			if hash == "" || textHash(vs.opts.embedText(n)) != hash {
				continue
			}
			accepted++
			offer(segmentChunk{id: id, path: n.FilePath, hash: hash, index: index, text: vs.getChunkText(id, index)}, similarity(q, candidate.Value, qn, norm(candidate.Value)))
		}
		if accepted >= k || len(candidates) < fetch || fetch == capN {
			stats.Exhausted = accepted < k && len(seen) < vs.idx.Len() && (fetch == capN || len(candidates) < fetch)
			break
		}
		fetch = min(capN, fetch*2)
	}
	ranked := append([]rankedChunk(nil), (*best)...)
	sort.Slice(ranked, func(i, j int) bool { return better(ranked[i], ranked[j]) })
	out := make([]SearchResult, 0, len(ranked))
	for _, r := range ranked {
		n, e := view.GetNode(ctx, r.chunk.id)
		if e == nil && n.FilePath == r.chunk.path && textHash(vs.opts.embedText(n)) == r.chunk.hash {
			out = append(out, SearchResult{Node: n, Score: r.score, ChunkIndex: r.chunk.index, ChunkText: r.chunk.text})
		}
	}
	return out, stats, nil
}
