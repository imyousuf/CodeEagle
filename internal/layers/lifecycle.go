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

// childBlocks reports ErrGeneration when a repository still parents another
// layer. Retain parents even if the child's own expiry will happen later in
// this sweep. A following sweep can remove the now-unused parent.
func childBlocks(ctx context.Context, txn *badger.Txn, repo, scope string) error {
	children := txn.NewIterator(badger.DefaultIteratorOptions)
	defer children.Close()
	p := []byte("lr\x00")
	for children.Seek(p); children.ValidForPrefix(p); children.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var child RepositoryState
		if err := children.Item().Value(func(b []byte) error { return decode(b, &child) }); err != nil {
			return err
		}
		if child.RepositoryID == repo && child.ParentScope == scope {
			return ErrGeneration
		}
	}
	return nil
}

// Expire deletes whole repository partitions that have not been checked out or
// queried for 14 days. live is a freshly probed scope/repository set; persisted
// CheckedOut alone cannot protect a worktree that was removed while offline.
// The revision and timestamp are rechecked inside the deletion. A manifest that
// does not fit in one transaction is journaled; readers keep the previous
// files until the metadata flip, and a conflicting use restores them.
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
		if _, _, err := s.settle(ctx, state.Scope); err != nil {
			return removed, err
		}
		current, err := s.RepositoryState(ctx, state.Scope, state.RepositoryID)
		if err != nil {
			return removed, err
		}
		if current.Generation != state.Generation || !current.LastUsed.Equal(state.LastUsed) {
			continue
		}
		err = s.publish(ctx, state.Scope, true, state.RepositoryID, current.Generation, publishOpts{VerifyUse: true, VerifyChildren: true, ExpectUsed: current.LastUsed}, func(txn *badger.Txn) ([]layerOp, []layerKV, error) {
			if err := childBlocks(ctx, txn, state.RepositoryID, state.Scope); err != nil {
				return nil, nil, err
			}
			fresh, err := repositoryState(txn, state.Scope, state.RepositoryID)
			if err != nil {
				return nil, nil, err
			}
			if fresh.Generation != state.Generation || !fresh.LastUsed.Equal(state.LastUsed) {
				return nil, nil, ErrGeneration
			}
			combined, err := metadata(txn, state.Scope)
			if err != nil {
				return nil, nil, err
			}
			if combined.Generation == ^uint64(0) {
				return nil, nil, errors.New("layer generation overflow")
			}
			var ops []layerOp
			if err := scanFiles(ctx, txn, state.Scope, func(p string, f File) error {
				if FileRepository(combined, f) == state.RepositoryID {
					ops = append(ops, layerOp{Path: p, Del: true})
				}
				return nil
			}); err != nil {
				return nil, nil, err
			}
			sort.Slice(ops, func(i, j int) bool { return ops[i].Path < ops[j].Path })
			combined.Partitioned = true
			combined.Generation++
			// Keep the scope metadata generation as a deletion revision. This
			// prevents an old cache entry from matching a newly recreated scope.
			data, err := encode(combined)
			if err != nil {
				return nil, nil, err
			}
			sets := []layerKV{
				{Key: repositoryKey(state.Scope, state.RepositoryID), Del: true},
				{Key: metaKey(state.Scope), Val: data},
			}
			return ops, sets, nil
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
