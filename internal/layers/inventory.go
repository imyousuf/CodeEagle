package layers

import (
	"context"
	"errors"
	"github.com/dgraph-io/badger/v4"
	"strings"
)

// MainState describes the committed, materialized repository, independent of
// the caller's worktree. Inventory mutations publish with its graph batch.
type MainState struct {
	RepositoryID, Scope, HeadCommit, ConfigHash, RetryPaths string
	PathPrefix, PreviousPrefix                              string
	PrefixChanged                                           bool
}
type Mutation struct {
	Key, Value []byte
	Remove     bool
}

func mainKey(repo string) []byte           { return []byte("mi\x00" + repo + "\x00") }
func mainFileKey(repo, path string) []byte { return []byte("mf\x00" + repo + "\x00" + path) }
func (s *Store) MainState(ctx context.Context, repo string) (MainState, error) {
	var m MainState
	if err := validRepository(repo); err != nil {
		return m, err
	}
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		item, err := txn.Get(mainKey(repo))
		if errors.Is(err, badger.ErrKeyNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return item.Value(func(b []byte) error { return decode(b, &m) })
	})
	return m, err
}
func (s *Store) MainFiles(ctx context.Context, repo string, paths []string) (map[string]File, error) {
	out := map[string]File{}
	if err := validRepository(repo); err != nil {
		return nil, err
	}
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		if paths != nil {
			for _, p := range paths {
				item, err := txn.Get(mainFileKey(repo, p))
				if errors.Is(err, badger.ErrKeyNotFound) {
					out[p] = File{RepositoryID: repo, Deleted: true}
					continue
				}
				if err != nil {
					return err
				}
				var f File
				if err := item.Value(func(b []byte) error { return decode(b, &f) }); err != nil {
					return err
				}
				out[p] = f
			}
			return nil
		}
		p := mainFileKey(repo, "")
		opts := badger.DefaultIteratorOptions
		opts.Prefix = p
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var f File
			if err := it.Item().Value(func(b []byte) error { return decode(b, &f) }); err != nil {
				return err
			}
			out[string(it.Item().Key()[len(p):])] = f
		}
		return nil
	})
	return out, err
}
func InventoryMutations(state MainState, files map[string]File) ([]Mutation, error) {
	if err := validRepository(state.RepositoryID); err != nil {
		return nil, err
	}
	if err := validScope(state.Scope); err != nil {
		return nil, err
	}
	var out []Mutation
	for p, f := range files {
		if p == "" || strings.ContainsRune(p, 0) {
			return nil, errors.New("invalid inventory path")
		}
		if f.RepositoryID != "" && f.RepositoryID != state.RepositoryID {
			return nil, errors.New("foreign inventory file")
		}
		f.RepositoryID = state.RepositoryID
		if f.Deleted {
			out = append(out, Mutation{Key: mainFileKey(state.RepositoryID, p), Remove: true})
			continue
		}
		if _, err := CacheKey(Metadata{}, p, f).Bytes(); err != nil {
			return nil, err
		}
		value, err := encode(f)
		if err != nil {
			return nil, err
		}
		out = append(out, Mutation{Key: mainFileKey(state.RepositoryID, p), Value: value})
	}
	data, err := encode(state)
	if err != nil {
		return nil, err
	}
	out = append(out, Mutation{Key: mainKey(state.RepositoryID), Value: data})
	return out, nil
}
