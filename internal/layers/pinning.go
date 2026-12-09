package layers

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/dgraph-io/badger/v4"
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
	if _, _, err := s.settle(ctx, scope); err != nil {
		return err
	}
	state, err := s.RepositoryState(ctx, scope, repo)
	if err != nil {
		return err
	}
	return s.publish(ctx, scope, true, repo, state.Generation, publishOpts{}, func(txn *badger.Txn) ([]layerOp, []layerKV, error) {
		state, err := repositoryState(txn, scope, repo)
		if err != nil {
			return nil, nil, err
		}
		if state.Generation == 0 {
			return nil, nil, errors.New("cannot pin unpublished repository layer")
		}
		combined, err := metadata(txn, scope)
		if err != nil {
			return nil, nil, err
		}
		var ops []layerOp
		for path, data := range values {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			key := append(prefix(scope), []byte(path)...)
			item, err := txn.Get(key)
			if err == nil {
				var existing File
				if err := item.Value(func(b []byte) error { return decode(b, &existing) }); err != nil {
					return nil, nil, err
				}
				if FileRepository(combined, existing) != repo {
					return nil, nil, fmt.Errorf("pin path %q belongs to another repository", path)
				}
				continue
			}
			if !errors.Is(err, badger.ErrKeyNotFound) {
				return nil, nil, err
			}
			ops = append(ops, layerOp{Path: path, Val: data})
		}
		sort.Slice(ops, func(i, j int) bool { return ops[i].Path < ops[j].Path })
		_, sets, err := planRepositoryBump(txn, combined, state)
		return ops, sets, err
	})
}

func planRepositoryBump(txn *badger.Txn, combined Metadata, state RepositoryState) (RepositoryState, []layerKV, error) {
	if combined.Generation == ^uint64(0) || state.Generation == ^uint64(0) {
		return state, nil, errors.New("layer generation overflow")
	}
	var sets []layerKV
	// Migrate the first repository's revision before bumping shared metadata.
	if _, err := txn.Get(repositoryKey(combined.Scope, combined.RepositoryID)); errors.Is(err, badger.ErrKeyNotFound) && !combined.Partitioned {
		data, err := encode(RepositoryState{Metadata: combined})
		if err != nil {
			return state, nil, err
		}
		sets = append(sets, layerKV{Key: repositoryKey(combined.Scope, combined.RepositoryID), Val: data})
	} else if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return state, nil, err
	}
	state.Generation = combined.Generation + 1
	combined.Generation++
	combined.Partitioned = true
	data, err := encode(state)
	if err != nil {
		return state, nil, err
	}
	sets = append(sets, layerKV{Key: repositoryKey(state.Scope, state.RepositoryID), Val: data})
	if combined.RepositoryID == state.RepositoryID {
		combined.BaseCommit = state.BaseCommit
		combined.HeadCommit = state.HeadCommit
	}
	data, err = encode(combined)
	if err != nil {
		return state, nil, err
	}
	sets = append(sets, layerKV{Key: metaKey(combined.Scope), Val: data})
	return state, sets, nil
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
	if _, _, err := s.settle(ctx, scope); err != nil {
		return err
	}
	state, err := s.RepositoryState(ctx, scope, repo)
	if err != nil {
		return err
	}
	return s.publish(ctx, scope, true, repo, state.Generation, publishOpts{}, func(txn *badger.Txn) ([]layerOp, []layerKV, error) {
		combined, err := metadata(txn, scope)
		if err != nil {
			return nil, nil, err
		}
		state, err := repositoryState(txn, scope, repo)
		if err != nil {
			return nil, nil, err
		}
		if state.Generation == 0 {
			return nil, nil, errors.New("cannot advance unpublished repository layer")
		}
		var ops []layerOp
		for path, f := range current {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			if path == "" || strings.ContainsRune(path, 0) {
				return nil, nil, errors.New("invalid pin path")
			}
			item, err := txn.Get(append(prefix(scope), []byte(path)...))
			if errors.Is(err, badger.ErrKeyNotFound) {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			var pin File
			if err := item.Value(func(b []byte) error { return decode(b, &pin) }); err != nil {
				return nil, nil, err
			}
			if FileRepository(combined, pin) != repo {
				continue
			}
			pin.RepositoryID = repo
			f.RepositoryID = repo
			if pin == f {
				ops = append(ops, layerOp{Path: path, Del: true})
			}
		}
		sort.Slice(ops, func(i, j int) bool { return ops[i].Path < ops[j].Path })
		state.BaseCommit = base
		_, sets, err := planRepositoryBump(txn, combined, state)
		return ops, sets, err
	})
}
