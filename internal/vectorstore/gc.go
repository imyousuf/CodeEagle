package vectorstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"strings"
)

// SweepEmbeddingCache is background-only maintenance. It marks live chunk
// texts in a read transaction and examines at most limit cache entries, with
// one short deletion transaction per entry. Unknown formats are retained.
// Chunks do not persist their embedding model identity, so all model variants
// of a live text are conservatively rooted. Publications cannot race marking.
func (b *BadgerPersistence) SweepEmbeddingCache(ctx context.Context, cursor []byte, limit int) ([]byte, int, error) {
	return b.sweepEmbeddingCache(ctx, cursor, limit, nil)
}
func (b *BadgerPersistence) sweepEmbeddingCache(ctx context.Context, cursor []byte, limit int, roots map[string]bool) ([]byte, int, error) {
	if limit <= 0 {
		return cursor, 0, nil
	}
	limit = min(limit, 1024)
	b.gcMu.Lock()
	defer b.gcMu.Unlock()
	live := map[string]bool{}
	for hash := range roots {
		live[hash] = true
	}
	var keys [][]byte
	var next []byte
	err := b.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		p := []byte(prefixChunk)
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var chunk ChunkEntry
			if err := it.Item().Value(func(data []byte) error { return json.Unmarshal(data, &chunk) }); err != nil {
				return err
			}
			live[fmt.Sprintf("%x", sha256.Sum256([]byte(chunk.ChunkText)))] = true
		}
		p = []byte("emb\x00")
		start := cursor
		if !bytes.HasPrefix(start, p) {
			start = p
		}
		for it.Seek(start); it.ValidForPrefix(p); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(keys) == limit {
				next = it.Item().KeyCopy(nil)
				break
			}
			keys = append(keys, it.Item().KeyCopy(nil))
		}
		return nil
	})
	if err != nil {
		return cursor, 0, err
	}
	removed := 0
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return cursor, removed, err
		}
		parts := strings.Split(string(key), "\x00")
		if len(parts) != 4 || live[parts[3]] {
			continue
		}
		if err := b.db.Update(func(txn *badger.Txn) error { return txn.Delete(key) }); err != nil {
			return cursor, removed, err
		}
		removed++
	}
	return next, removed, nil
}

func (s *VectorStore) SweepEmbeddingCache(ctx context.Context, cursor []byte, limit int) ([]byte, int, error) {
	s.validationMu.RLock()
	defer s.validationMu.RUnlock()
	if s.persistence == nil {
		return nil, 0, nil
	}
	roots := map[string]bool{}
	if graph, ok := s.graphSource.(*embedded.BranchStore); ok {
		err := graph.Snapshot(ctx, func(snapshot context.Context) error {
			backend := graph.LayerStorage()
			manifests, err := layers.NewStore(backend).Manifests(snapshot)
			if err != nil {
				return err
			}
			for _, m := range manifests {
				index, err := layers.BuildIndex(snapshot, backend.Cache(), m)
				if err != nil {
					return err
				}
				for _, h := range s.EmbeddingHashes(index.Nodes()) {
					roots[h] = true
				}
			}
			return nil
		})
		if err != nil {
			return cursor, 0, err
		}
	}
	return s.persistence.sweepEmbeddingCache(ctx, cursor, limit, roots)
}
