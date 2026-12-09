package vectorstore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strconv"
	"strings"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// EmbeddingCacheKey is the additive, NUL-separated cache key format. model is
// a fingerprint of provider, model and embedding instructions; hash is SHA-256
// of the exact chunk supplied to Embed (not the legacy per-node FNV hash).
func EmbeddingCacheKey(model string, dimensions int, hash string) string {
	return "emb\x00" + model + "\x00" + strconv.Itoa(dimensions) + "\x00" + hash
}
func cacheKey(model string, dimensions int, hash string) string {
	return EmbeddingCacheKey(model, dimensions, hash)
}

// Dirty reports whether the index needs saving. Cached provider outputs are
// written through separately and do not require an HNSW export.
func (vs *Store) Dirty() bool { vs.mu.RLock(); defer vs.mu.RUnlock(); return vs.dirty }

// PruneMissing is the removal-only full-scan fallback for callers without a
// removed-ID journal. It spends no embedding budget.
func (vs *Store) PruneMissing(ctx context.Context) (int, error) {
	if vs.opts.readOnly {
		return 0, ErrReadOnly
	}
	if vs.detached() {
		return 0, ErrDetached
	}
	stale, _, err := vs.gaps(ctx, nil)
	if err != nil {
		return 0, err
	}
	for _, id := range stale {
		if err := vs.RemoveNode(ctx, id); err != nil {
			return 0, err
		}
	}
	return len(stale), nil
}

func (vs *Store) writableLocked() error {
	if vs.p == nil {
		return ErrDetached
	}
	if vs.opts.readOnly {
		return ErrReadOnly
	}
	return nil
}
func (vs *Store) nodeHashLocked(id string) (string, error) {
	if p, ok := vs.p.(PointPersistence); ok {
		return p.TextHash(id)
	}
	hashes, err := vs.textHashes()
	return hashes[id], err
}
func (vs *Store) nodeKeysLocked(id string) ([]string, error) {
	if p, ok := vs.p.(PointPersistence); ok {
		return p.NodeChunkKeys(id)
	}
	var keys []string
	err := vs.eachChunkKey(func(k string) {
		if strings.HasPrefix(k, id+":") {
			keys = append(keys, k)
		}
	})
	return keys, err
}

type preparedNode struct {
	id, text, hash  string
	epoch, revision uint64
	chunks          []string
	vectors         [][]float32
	remaining       int
	queued          bool
}
type chunkRef struct {
	node  *preparedNode
	index int
}
type chunkRequest struct {
	text, hash string
	refs       []chunkRef
}

func validVector(v []float32, dimensions int) bool {
	if dimensions <= 0 || len(v) != dimensions {
		return false
	}
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return false
		}
	}
	return true
}

// indexChanges takes immutable text snapshots, embeds outside mu, then checks
// the graph text and request generation again before publishing a whole node.
// A failed or superseded request leaves the previous vectors intact.
func (vs *Store) indexChanges(ctx context.Context, nodes []*graph.Node, progress func(int, int)) (int, error) {
	vs.mu.Lock()
	if err := vs.writableLocked(); err != nil {
		vs.mu.Unlock()
		return 0, err
	}
	if vs.embedder == nil {
		vs.mu.Unlock()
		return 0, fmt.Errorf("no embedding provider")
	}
	identity, _ := json.Marshal([]string{vs.embedder.Name(), vs.embedder.ModelName(), vs.embedConfig()})
	model, dimensions := string(identity), vs.embedder.Dimensions()
	vs.mu.Unlock()
	var requests []*chunkRequest
	byHash := make(map[string]*chunkRequest)
	var ready []*preparedNode
	queueReady := func(n *preparedNode) {
		if n.remaining == 0 && !n.queued {
			ready = append(ready, n)
			n.queued = true
		}
	}
	for _, node := range nodes {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		text := vs.opts.embedText(node)
		vs.mu.Lock()
		if err := vs.writableLocked(); err != nil {
			vs.mu.Unlock()
			return 0, err
		}
		current, err := vs.graphDB.GetNode(ctx, node.ID)
		if err != nil || current == nil || vs.opts.embedText(current) != text {
			vs.mu.Unlock()
			continue
		}
		if !vs.IsEmbeddable(node.Type) || text == "" {
			vs.revisions[node.ID]++
			vs.removeNodeVectors(node.ID)
			vs.mu.Unlock()
			continue
		}
		hash := textHash(text)
		stored, err := vs.nodeHashLocked(node.ID)
		if err != nil {
			vs.mu.Unlock()
			return 0, err
		}
		_, exists := vs.idx.Lookup(chunkKey(node.ID, 0))
		if exists && stored == hash {
			vs.mu.Unlock()
			continue
		}
		vs.revisions[node.ID]++
		n := &preparedNode{id: node.ID, text: text, hash: hash, epoch: vs.epoch, revision: vs.revisions[node.ID], chunks: Chunk(text, vs.opts.chunk)}
		n.vectors = make([][]float32, len(n.chunks))
		for i, chunk := range n.chunks {
			chunkHash := fmt.Sprintf("%x", sha256.Sum256([]byte(chunk)))
			if cache, ok := vs.p.(EmbeddingCache); ok {
				v, err := cache.CachedEmbedding(model, dimensions, chunkHash)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					vs.mu.Unlock()
					return 0, err
				}
				if err == nil && validVector(v, dimensions) {
					n.vectors[i] = v
					continue
				}
			}
			n.remaining++
			request := byHash[chunkHash]
			if request == nil {
				request = &chunkRequest{text: chunk, hash: chunkHash}
				byHash[chunkHash] = request
				requests = append(requests, request)
			}
			request.refs = append(request.refs, chunkRef{n, i})
		}
		vs.mu.Unlock()
		queueReady(n)
	}
	indexed := 0
	publish := func() error {
		for _, n := range ready {
			if err := ctx.Err(); err != nil {
				return err
			}
			vs.mu.Lock()
			if err := vs.writableLocked(); err != nil {
				vs.mu.Unlock()
				return err
			}
			if n.epoch != vs.epoch || n.revision != vs.revisions[n.id] {
				vs.mu.Unlock()
				continue
			}
			current, err := vs.graphDB.GetNode(ctx, n.id)
			if err != nil || current == nil || !vs.IsEmbeddable(current.Type) || vs.opts.embedText(current) != n.text {
				vs.mu.Unlock()
				continue
			}
			oldKeys, err := vs.nodeKeysLocked(n.id)
			if err != nil {
				vs.mu.Unlock()
				return err
			}
			entries := make([]ChunkEntry, len(n.chunks))
			for i, text := range n.chunks {
				entries[i] = ChunkEntry{NodeID: n.id, ChunkIndex: i, ChunkText: text, FilePath: current.FilePath, TextHash: n.hash}
			}
			if writer, ok := vs.p.(NodeReplacer); ok {
				err = writer.ReplaceNode(n.id, entries, n.hash)
			} else {
				err = vs.p.DeleteNode(n.id)
				for i := 0; err == nil && i < len(entries); i++ {
					err = vs.p.PutChunk(chunkKey(n.id, i), entries[i])
				}
				if err == nil {
					err = vs.putTextHashes(map[string]string{n.id: n.hash})
				}
			}
			if err != nil {
				vs.mu.Unlock()
				return fmt.Errorf("publish node %s: %w", n.id, err)
			}
			for _, key := range oldKeys {
				delete(vs.chunkMeta, key)
				if vs.idx.Delete(key) {
					vs.deleted++
				}
			}
			if vs.idx.Len() == 0 {
				vs.idx = newGraph()
				vs.deleted = 0
			}
			for i, v := range n.vectors {
				vs.chunkMeta[chunkKey(n.id, i)] = ChunkMetadata{FilePath: current.FilePath, TextHash: n.hash}
				vs.addLocked(chunkKey(n.id, i), v)
			}
			vs.dirty = true
			vs.mu.Unlock()
			indexed++
			if progress != nil {
				progress(indexed, len(nodes))
			}
		}
		ready = ready[:0]
		return nil
	}
	if err := publish(); err != nil {
		return indexed, err
	}
	for from := 0; from < len(requests); from += EmbedBatchSize {
		if err := ctx.Err(); err != nil {
			return indexed, err
		}
		batch := requests[from:min(from+EmbedBatchSize, len(requests))]
		texts := make([]string, len(batch))
		for i, r := range batch {
			texts[i] = r.text
		}
		vectors, err := vs.embedder.Embed(ctx, texts) // NEVER hold mu across a model call.
		if err != nil {
			return indexed, fmt.Errorf("embed batch of %d: %w", len(batch), err)
		}
		if len(vectors) != len(batch) {
			return indexed, fmt.Errorf("embed returned %d vectors for %d chunks", len(vectors), len(batch))
		}
		for _, v := range vectors {
			if !validVector(v, dimensions) {
				return indexed, fmt.Errorf("embed returned invalid vector (want %d finite dimensions)", dimensions)
			}
		}
		vs.mu.Lock()
		if err := vs.writableLocked(); err != nil {
			vs.mu.Unlock()
			return indexed, err
		}
		if cache, ok := vs.p.(EmbeddingCache); ok {
			for i, r := range batch {
				if err := cache.CacheEmbedding(model, dimensions, r.hash, vectors[i]); err != nil {
					vs.mu.Unlock()
					return indexed, err
				}
			}
			vs.cacheRevision++
		}
		vs.mu.Unlock()
		for i, r := range batch {
			for _, ref := range r.refs {
				ref.node.vectors[ref.index] = vectors[i]
				ref.node.remaining--
				queueReady(ref.node)
			}
		}
		if err := publish(); err != nil {
			return indexed, err
		}
	}
	return indexed, nil
}

// ReconcileChanges updates exactly the supplied nodes and removes only known
// removed IDs. It never calls gaps/QueryNodes or inspects unrelated scopes.
func (vs *Store) ReconcileChanges(ctx context.Context, nodes []*graph.Node, removed []string, limit int) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	count := 0
	seenRemoved := make(map[string]bool)
	for _, id := range removed {
		if seenRemoved[id] {
			continue
		}
		seenRemoved[id] = true
		if _, ok := vs.Vector(id); ok {
			count++
		}
		if err := vs.RemoveNode(ctx, id); err != nil {
			return 0, count, err
		}
	}
	var pending, empty []*graph.Node
	seen := make(map[string]bool)
	vs.mu.RLock()
	if err := vs.writableLocked(); err != nil {
		vs.mu.RUnlock()
		return 0, count, err
	}
	for _, n := range nodes {
		if seen[n.ID] {
			continue
		}
		seen[n.ID] = true
		text := vs.opts.embedText(n)
		if !vs.IsEmbeddable(n.Type) || text == "" {
			empty = append(empty, n)
			continue
		}
		hash, err := vs.nodeHashLocked(n.ID)
		if err != nil {
			vs.mu.RUnlock()
			return 0, count, err
		}
		_, exists := vs.idx.Lookup(chunkKey(n.ID, 0))
		if !exists || hash != textHash(text) {
			pending = append(pending, n)
		}
	}
	vs.mu.RUnlock()
	for _, n := range empty {
		_, before := vs.Vector(n.ID)
		if err := vs.IndexNode(ctx, n); err != nil {
			return 0, count, err
		}
		if _, after := vs.Vector(n.ID); before && !after {
			count++
		}
	}
	// Only nodes that actually need replacement consume the backfill budget.
	if limit > 0 && len(pending) > limit {
		pending = pending[:limit]
	}
	added, err := vs.indexChanges(ctx, pending, nil)
	return added, count, err
}
