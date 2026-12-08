package vectorstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"strings"
)

// SweepEmbeddingCache is background-only maintenance. It marks live chunk
// texts in a read transaction and examines at most limit cache entries, with
// one short deletion transaction per entry. Unknown formats are retained.
// Chunks do not persist their embedding model identity, so all model variants
// of a live text are conservatively rooted. Publications cannot race marking.
func (b *BadgerPersistence) SweepEmbeddingCache(ctx context.Context, cursor []byte, limit int) ([]byte, int, error) {
	if limit <= 0 {
		return cursor, 0, nil
	}
	limit = min(limit, 1024)
	b.gcMu.Lock()
	defer b.gcMu.Unlock()
	live := map[string]bool{}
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
	return s.persistence.SweepEmbeddingCache(ctx, cursor, limit)
}
