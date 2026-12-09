package layers

import (
	"context"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"strings"
	"time"
)

// RepositoryState separates independent repository heads and lifecycle from
// the shared scope generation. Generation here is a repository revision.
type RepositoryState struct {
	Metadata
	LastUsed   time.Time
	CheckedOut bool
}

func repositoryKey(scope, repo string) []byte {
	return []byte("lr\x00" + scope + "\x00" + repo + "\x00")
}
func validRepository(repo string) error {
	if repo == "" || strings.ContainsRune(repo, 0) {
		return errors.New("invalid repository identity")
	}
	return nil
}
func repositoryState(txn *badger.Txn, scope, repo string) (RepositoryState, error) {
	state := RepositoryState{Metadata: Metadata{Scope: scope, RepositoryID: repo}}
	item, err := txn.Get(repositoryKey(scope, repo))
	if errors.Is(err, badger.ErrKeyNotFound) {
		old, e := metadata(txn, scope)
		if e != nil {
			return state, e
		}
		if old.RepositoryID == repo && !old.Partitioned {
			state.Metadata = old
		}
		return state, nil
	}
	if err != nil {
		return state, err
	}
	err = item.Value(func(b []byte) error { return decode(b, &state) })
	return state, err
}
func (s *Store) RepositoryState(ctx context.Context, scope, repo string) (RepositoryState, error) {
	if err := validScope(scope); err != nil {
		return RepositoryState{}, err
	}
	if err := validRepository(repo); err != nil {
		return RepositoryState{}, err
	}
	var state RepositoryState
	err := s.backend.Read(ctx, func(txn *badger.Txn) error { var err error; state, err = repositoryState(txn, scope, repo); return err })
	return state, err
}
func scanFiles(ctx context.Context, txn *badger.Txn, scope string, visit func(string, File) error) error {
	p := prefix(scope)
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
		if err := visit(string(it.Item().Key()[len(p):]), f); err != nil {
			return err
		}
	}
	return nil
}
func (s *Store) LoadRepository(ctx context.Context, scope, repo string) (Manifest, error) {
	m := Manifest{Files: map[string]File{}}
	if err := validScope(scope); err != nil {
		return m, err
	}
	if err := validRepository(repo); err != nil {
		return m, err
	}
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		state, err := repositoryState(txn, scope, repo)
		if err != nil {
			return err
		}
		m.Metadata = state.Metadata
		combined, err := metadata(txn, scope)
		if err != nil {
			return err
		}
		return scanFiles(ctx, txn, scope, func(p string, f File) error {
			if FileRepository(combined, f) == repo {
				m.Files[p] = f
			}
			return nil
		})
	})
	return m, err
}

// ReplaceRepository updates only this repository. expected is its revision,
// not the shared scope generation: another repository's publication cannot
// invalidate this repository's prepared diff. Both revisions bump atomically.
func (s *Store) ReplaceRepository(ctx context.Context, m Manifest, expected uint64) (Manifest, error) {
	if m.ParentScope != "" {
		if err := validScope(m.ParentScope); err != nil {
			return Manifest{}, err
		}
		if m.ParentScope == m.Scope {
			return Manifest{}, errors.New("layer cannot parent itself")
		}
	}
	if err := validScope(m.Scope); err != nil {
		return Manifest{}, err
	}
	if err := validRepository(m.RepositoryID); err != nil {
		return Manifest{}, err
	}
	values := map[string][]byte{}
	files := map[string]File{}
	for p, f := range m.Files {
		if p == "" || strings.ContainsRune(p, 0) {
			return Manifest{}, errors.New("invalid manifest path")
		}
		if f.RepositoryID != "" && f.RepositoryID != m.RepositoryID {
			return Manifest{}, errors.New("foreign repository entry")
		}
		f.RepositoryID = m.RepositoryID
		if f.Deleted {
			if f.Blob != "" || f.ParserVersion != "" || f.ConfigHash != "" {
				return Manifest{}, errors.New("tombstone carries cache identity")
			}
		} else {
			if _, err := CacheKey(m.Metadata, p, f).Bytes(); err != nil {
				return Manifest{}, err
			}
			if _, hit, err := s.backend.Cache().Get(ctx, CacheKey(m.Metadata, p, f)); err != nil {
				return Manifest{}, err
			} else if !hit {
				return Manifest{}, fmt.Errorf("missing parse artifact for %q", p)
			}
		}
		data, err := encode(f)
		if err != nil {
			return Manifest{}, err
		}
		values[p] = data
		files[p] = f
	}
	var published Metadata
	err := s.backend.Update(ctx, m.Scope, func(txn *badger.Txn) error {
		if m.ParentScope != "" {
			parent, err := repositoryState(txn, m.ParentScope, m.RepositoryID)
			if err != nil {
				return err
			}
			if parent.Generation > 0 {
				if parent.ParentScope != "" {
					return errors.New("dirty layers require a committed parent")
				}
				// Touch the parent's record without changing its contents. This
				// conflicts with concurrent expiry, preventing orphan children.
				data, err := encode(parent)
				if err != nil {
					return err
				}
				if err := txn.Set(repositoryKey(parent.Scope, parent.RepositoryID), data); err != nil {
					return err
				}
			} else {
				item, err := txn.Get(mainKey(m.RepositoryID))
				if err != nil {
					return fmt.Errorf("missing layer parent: %w", err)
				}
				var main MainState
				if err := item.Value(func(b []byte) error { return decode(b, &main) }); err != nil {
					return err
				}
				if main.Scope != m.ParentScope {
					return errors.New("missing committed parent")
				}
			}
		}
		combined, err := metadata(txn, m.Scope)
		if err != nil {
			return err
		}
		old, err := repositoryState(txn, m.Scope, m.RepositoryID)
		if err != nil {
			return err
		}
		if old.Generation != expected {
			return ErrGeneration
		}
		if combined.Generation == ^uint64(0) || old.Generation == ^uint64(0) {
			return errors.New("layer generation overflow")
		}
		// Preserve a legacy repository's revision before the combined generation
		// changes; existing files can keep their legacy identity fallback.
		if combined.Generation > 0 && !combined.Partitioned {
			key := repositoryKey(m.Scope, combined.RepositoryID)
			if _, err := txn.Get(key); errors.Is(err, badger.ErrKeyNotFound) {
				data, err := encode(RepositoryState{Metadata: combined})
				if err != nil {
					return err
				}
				if err := txn.Set(key, data); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
		}
		var remove []string
		if err := scanFiles(ctx, txn, m.Scope, func(p string, f File) error {
			if FileRepository(combined, f) == m.RepositoryID {
				remove = append(remove, p)
			} else if _, ok := values[p]; ok {
				return fmt.Errorf("manifest path %q belongs to another repository", p)
			}
			return nil
		}); err != nil {
			return err
		}
		for _, p := range remove {
			if err := txn.Delete(append(prefix(m.Scope), []byte(p)...)); err != nil {
				return err
			}
		}
		for p, data := range values {
			if err := txn.Set(append(prefix(m.Scope), []byte(p)...), data); err != nil {
				return err
			}
		}
		published = m.Metadata
		published.Generation = combined.Generation + 1
		old.Metadata = published
		old.LastUsed = time.Now().UTC()
		data, err := encode(old)
		if err != nil {
			return err
		}
		if err := txn.Set(repositoryKey(m.Scope, m.RepositoryID), data); err != nil {
			return err
		}
		if combined.Generation == 0 {
			combined = m.Metadata
		}
		combined.Generation++
		combined.Partitioned = true
		if combined.RepositoryID == m.RepositoryID {
			combined.ParentScope = m.ParentScope
			combined.BaseCommit = m.BaseCommit
			combined.HeadCommit = m.HeadCommit
		}
		data, err = encode(combined)
		if err != nil {
			return err
		}
		return txn.Set(metaKey(m.Scope), data)
	})
	if err != nil {
		return Manifest{}, err
	}
	return Manifest{Metadata: published, Files: files}, nil
}
