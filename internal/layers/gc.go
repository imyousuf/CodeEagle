package layers

import (
	"bytes"
	"context"
	"errors"
	"github.com/dgraph-io/badger/v4"
	"strings"
)

// SweepParseCache examines at most limit artifacts. Callers hold the database
// owner's code/preparation mutex; pending unpublished parses are otherwise not
// roots yet. Every deletion rechecks roots in its own short transaction. Old
// request snapshots retain deleted versions through Badger MVCC.
func (s *Store) SweepParseCache(ctx context.Context, cursor []byte, limit int) ([]byte, int, error) {
	if limit <= 0 {
		return cursor, 0, nil
	}
	limit = min(limit, 1024)
	prefix := []byte("pc\x00")
	start := cursor
	if !bytes.HasPrefix(start, prefix) {
		start = prefix
	}
	var keys [][]byte
	var next []byte
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = prefix
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(start); it.ValidForPrefix(prefix); it.Next() {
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
		deleted := false
		err := s.backend.Update(ctx, "@cache", func(txn *badger.Txn) error {
			// An interrupted oversized publication can reference prepared artifacts
			// that are not in the main inventory until its final chunk. Defer GC.
			it := txn.NewIterator(badger.DefaultIteratorOptions)
			p := []byte("publication\x00")
			it.Seek(p)
			publishing := it.ValidForPrefix(p)
			it.Close()
			if publishing {
				return nil
			}
			rooted, err := s.artifactRooted(ctx, txn, key)
			if err != nil || rooted {
				return err
			}
			if err := txn.Delete(key); err != nil {
				return err
			}
			deleted = true
			return nil
		})
		if err != nil {
			return cursor, removed, err
		}
		if deleted {
			removed++
		}
	}
	return next, removed, nil
}

func (s *Store) artifactRooted(ctx context.Context, txn *badger.Txn, key []byte) (bool, error) {
	parts := strings.Split(string(key), "\x00")
	if len(parts) != 7 || parts[0] != "pc" || parts[6] != "" {
		return true, nil
	}
	repo, path := parts[1], parts[4]
	matches := func(m Metadata, f File) bool {
		if f.Deleted {
			return false
		}
		k, err := CacheKey(m, path, f).Bytes()
		return err == nil && bytes.Equal(k, key)
	}
	if item, err := txn.Get(mainFileKey(repo, path)); err == nil {
		var f File
		if err := item.Value(func(b []byte) error { return decode(b, &f) }); err != nil {
			return false, err
		}
		if matches(Metadata{RepositoryID: repo}, f) {
			return true, nil
		}
	} else if !errors.Is(err, badger.ErrKeyNotFound) {
		return false, err
	}
	it := txn.NewIterator(badger.DefaultIteratorOptions)
	defer it.Close()
	p := []byte("lm\x00")
	for it.Seek(p); it.ValidForPrefix(p); it.Next() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var m Metadata
		if err := it.Item().Value(func(b []byte) error { return decode(b, &m) }); err != nil {
			return false, err
		}
		item, err := txn.Get(append(prefix(m.Scope), []byte(path)...))
		if errors.Is(err, badger.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		var f File
		if err := item.Value(func(b []byte) error { return decode(b, &f) }); err != nil {
			return false, err
		}
		if matches(m, f) {
			return true, nil
		}
	}
	return false, nil
}
