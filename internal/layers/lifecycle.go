package layers

import (
	"context"
	"errors"
	"github.com/dgraph-io/badger/v4"
	"sort"
	"strings"
	"time"
)

const IdleLifetime = 14 * 24 * time.Hour

// Repositories enumerates small metadata records, not graph nodes or artifacts.
func (s *Store) Repositories(ctx context.Context) ([]RepositoryState, error) {
	var out []RepositoryState
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		for _, p := range []string{"lm\x00", "lr\x00"} {
			it := txn.NewIterator(badger.DefaultIteratorOptions)
			for it.Seek([]byte(p)); it.ValidForPrefix([]byte(p)); it.Next() {
				if err := ctx.Err(); err != nil {
					it.Close()
					return err
				}
				var state RepositoryState
				err := it.Item().Value(func(b []byte) error {
					if p == "lm\x00" {
						var m Metadata
						if err := decode(b, &m); err != nil {
							return err
						}
						if !m.Partitioned {
							state.Metadata = m
						}
						return nil
					}
					return decode(b, &state)
				})
				if err != nil {
					it.Close()
					return err
				}
				if state.Generation > 0 {
					out = append(out, state)
				}
			}
			it.Close()
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].Scope == out[j].Scope {
			return out[i].RepositoryID < out[j].RepositoryID
		}
		return out[i].Scope < out[j].Scope
	})
	return out, err
}

// Touch records checked-out/query usage. Callers rate-limit this bookkeeping;
// it does not rewrite manifests or invalidate their parser index generation.
func (s *Store) Touch(ctx context.Context, scope, repo string, checkedOut bool, now time.Time) error {
	if err := validScope(scope); err != nil {
		return err
	}
	if err := validRepository(repo); err != nil {
		return err
	}
	return s.backend.Update(ctx, scope, func(txn *badger.Txn) error {
		state, err := repositoryState(txn, scope, repo)
		if err != nil {
			return err
		}
		if state.Generation == 0 {
			return errors.New("unknown repository layer")
		}
		if now.Before(state.LastUsed) {
			now = state.LastUsed
		}
		state.LastUsed = now
		state.CheckedOut = checkedOut
		combined, err := metadata(txn, scope)
		if err != nil {
			return err
		}
		if !combined.Partitioned {
			combined.Partitioned = true
			data, err := encode(combined)
			if err != nil {
				return err
			}
			if err := txn.Set(metaKey(scope), data); err != nil {
				return err
			}
		}
		data, err := encode(state)
		if err != nil {
			return err
		}
		return txn.Set(repositoryKey(scope, repo), data)
	})
}

// Expire deletes whole repository partitions that have not been checked out or
// queried for 14 days. live is a freshly probed scope/repository set; persisted
// CheckedOut alone cannot protect a worktree that was removed while offline.
// The revision and timestamp are rechecked inside every deletion transaction.
func (s *Store) Expire(ctx context.Context, now time.Time, live map[string]bool, limit int) (int, error) {
	states, err := s.Repositories(ctx)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, state := range states {
		if limit > 0 && removed >= limit {
			break
		}
		if live[state.Scope+"\x00"+state.RepositoryID] || state.LastUsed.IsZero() || now.Sub(state.LastUsed) < IdleLifetime {
			continue
		}
		err := s.backend.Update(ctx, state.Scope, func(txn *badger.Txn) error {
			// Retain parents even if the child's own expiry will happen later
			// in this sweep. A following sweep can remove the now-unused parent.
			children := txn.NewIterator(badger.DefaultIteratorOptions)
			p := []byte("lr\x00")
			for children.Seek(p); children.ValidForPrefix(p); children.Next() {
				if err := ctx.Err(); err != nil {
					children.Close()
					return err
				}
				var child RepositoryState
				if err := children.Item().Value(func(b []byte) error { return decode(b, &child) }); err != nil {
					children.Close()
					return err
				}
				if child.RepositoryID == state.RepositoryID && child.ParentScope == state.Scope {
					children.Close()
					return ErrGeneration
				}
			}
			children.Close()
			current, err := repositoryState(txn, state.Scope, state.RepositoryID)
			if err != nil {
				return err
			}
			if current.Generation != state.Generation || !current.LastUsed.Equal(state.LastUsed) {
				return ErrGeneration
			}
			combined, err := metadata(txn, state.Scope)
			if err != nil {
				return err
			}
			var keys [][]byte
			if err := scanFiles(ctx, txn, state.Scope, func(p string, f File) error {
				if FileRepository(combined, f) == state.RepositoryID {
					keys = append(keys, append(prefix(state.Scope), []byte(p)...))
				}
				return nil
			}); err != nil {
				return err
			}
			for _, k := range keys {
				if err := txn.Delete(k); err != nil {
					return err
				}
			}
			if err := txn.Delete(repositoryKey(state.Scope, state.RepositoryID)); err != nil {
				return err
			}
			combined.Partitioned = true
			combined.Generation++
			// Keep the empty scope metadata generation as a deletion revision. This
			// prevents an old cache entry from matching a newly recreated scope.
			data, err := encode(combined)
			if err != nil {
				return err
			}
			return txn.Set(metaKey(state.Scope), data)
		})
		if errors.Is(err, ErrGeneration) {
			continue
		}
		if err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// ReferencedCacheKeys is a conservative mark set of every persisted manifest.
func (s *Store) ReferencedCacheKeys(ctx context.Context) (map[string]bool, error) {
	marked := map[string]bool{}
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		p := []byte("lm\x00")
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			var m Metadata
			if err := it.Item().Value(func(b []byte) error { return decode(b, &m) }); err != nil {
				return err
			}
			scope := strings.TrimSuffix(string(it.Item().Key()[len(p):]), "\x00")
			if err := scanFiles(ctx, txn, scope, func(path string, f File) error {
				if f.Deleted {
					return nil
				}
				key, err := CacheKey(m, path, f).Bytes()
				if err != nil {
					return err
				}
				marked[string(key)] = true
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return marked, err
}
