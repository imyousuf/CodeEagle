package layers

import (
	"context"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"strings"
)

// PinRepository preserves a live repository layer's inherited file versions
// before main publishes. old contains every changing path, including deleted
// sentinels for newly added files. Explicit layer entries always win. This
// operation never changes another repository's entries or head metadata.
func (s *Store) PinRepository(ctx context.Context, scope, repo string, old map[string]File) error {
	if err := validScope(scope); err != nil {
		return err
	}
	if err := validRepository(repo); err != nil {
		return err
	}
	// Main inventory supplies already validated artifact identities. Check
	// their presence without decoding every file again for every live branch;
	// pinning is metadata work, independent of the number of symbols per file.
	values := map[string][]byte{}
	for path, f := range old {
		if path == "" || strings.ContainsRune(path, 0) {
			return errors.New("invalid pin path")
		}
		if f.RepositoryID != "" && f.RepositoryID != repo {
			return errors.New("foreign pin identity")
		}
		f.RepositoryID = repo
		if !f.Deleted {
			key, err := CacheKey(Metadata{RepositoryID: repo}, path, f).Bytes()
			if err != nil {
				return err
			}
			if err := s.backend.Read(ctx, func(txn *badger.Txn) error { _, err := txn.Get(key); return err }); errors.Is(err, badger.ErrKeyNotFound) {
				return fmt.Errorf("missing pin artifact for %q", path)
			} else if err != nil {
				return err
			}
		}
		data, err := encode(f)
		if err != nil {
			return err
		}
		values[path] = data
	}
	return s.backend.Update(ctx, scope, func(txn *badger.Txn) error {
		state, err := repositoryState(txn, scope, repo)
		if err != nil {
			return err
		}
		if state.Generation == 0 {
			return errors.New("cannot pin unpublished repository layer")
		}
		combined, err := metadata(txn, scope)
		if err != nil {
			return err
		}
		for path, data := range values {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := append(prefix(scope), []byte(path)...)
			item, err := txn.Get(key)
			if err == nil {
				var existing File
				if err := item.Value(func(b []byte) error { return decode(b, &existing) }); err != nil {
					return err
				}
				if FileRepository(combined, existing) != repo {
					return fmt.Errorf("pin path %q belongs to another repository", path)
				}
				continue
			}
			if !errors.Is(err, badger.ErrKeyNotFound) {
				return err
			}
			if err := txn.Set(key, data); err != nil {
				return err
			}
		}
		return bumpRepository(txn, combined, state)
	})
}

func bumpRepository(txn *badger.Txn, combined Metadata, state RepositoryState) error {
	if combined.Generation == ^uint64(0) || state.Generation == ^uint64(0) {
		return errors.New("layer generation overflow")
	}
	// Migrate the first repository's revision before bumping shared metadata.
	if _, err := txn.Get(repositoryKey(combined.Scope, combined.RepositoryID)); errors.Is(err, badger.ErrKeyNotFound) && !combined.Partitioned {
		data, err := encode(RepositoryState{Metadata: combined})
		if err != nil {
			return err
		}
		if err := txn.Set(repositoryKey(combined.Scope, combined.RepositoryID), data); err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	state.Generation = combined.Generation + 1
	combined.Generation++
	combined.Partitioned = true
	data, err := encode(state)
	if err != nil {
		return err
	}
	if err := txn.Set(repositoryKey(state.Scope, state.RepositoryID), data); err != nil {
		return err
	}
	if combined.RepositoryID == state.RepositoryID {
		combined.BaseCommit = state.BaseCommit
		combined.HeadCommit = state.HeadCommit
	}
	data, err = encode(combined)
	if err != nil {
		return err
	}
	return txn.Set(metaKey(combined.Scope), data)
}

// FinishAdvance runs after main publication. Matching pins can now fall through
// to main; unequal entries keep the branch's old view. Only baseCommit changes.
func (s *Store) FinishAdvance(ctx context.Context, scope, repo, base string, current map[string]File) error {
	if err := validScope(scope); err != nil {
		return err
	}
	if err := validRepository(repo); err != nil {
		return err
	}
	return s.backend.Update(ctx, scope, func(txn *badger.Txn) error {
		combined, err := metadata(txn, scope)
		if err != nil {
			return err
		}
		state, err := repositoryState(txn, scope, repo)
		if err != nil {
			return err
		}
		if state.Generation == 0 {
			return errors.New("cannot advance unpublished repository layer")
		}
		for path, f := range current {
			if err := ctx.Err(); err != nil {
				return err
			}
			if path == "" || strings.ContainsRune(path, 0) {
				return errors.New("invalid pin path")
			}
			item, err := txn.Get(append(prefix(scope), []byte(path)...))
			if errors.Is(err, badger.ErrKeyNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			var pin File
			if err := item.Value(func(b []byte) error { return decode(b, &pin) }); err != nil {
				return err
			}
			if FileRepository(combined, pin) != repo {
				continue
			}
			pin.RepositoryID = repo
			f.RepositoryID = repo
			if pin == f {
				if err := txn.Delete(append(prefix(scope), []byte(path)...)); err != nil {
					return err
				}
			}
		}
		state.BaseCommit = base
		return bumpRepository(txn, combined, state)
	})
}
