package layers

import (
	"context"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"os"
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
	p, err := visiblePrefix(txn, scope)
	if err != nil {
		return err
	}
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
	timingsOn := os.Getenv("CODEEAGLE_TIMINGS") == "1"
	started := time.Now()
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
	type cacheCheck struct {
		path string
		key  []byte
	}
	checks := make([]cacheCheck, 0, len(m.Files))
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
			keyBytes, err := CacheKey(m.Metadata, p, f).Bytes()
			if err != nil {
				return Manifest{}, err
			}
			checks = append(checks, cacheCheck{path: p, key: keyBytes})
		}
		data, err := encode(f)
		if err != nil {
			return Manifest{}, err
		}
		values[p] = data
		files[p] = f
	}
	if len(checks) > 0 {
		if err := s.backend.Read(ctx, func(txn *badger.Txn) error {
			for _, check := range checks {
				if err := ctx.Err(); err != nil {
					return err
				}
				if _, err := txn.Get(check.key); errors.Is(err, badger.ErrKeyNotFound) {
					return fmt.Errorf("missing parse artifact for %q", check.path)
				} else if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return Manifest{}, err
		}
	}
	validateDur := time.Since(started)
	publishStart := time.Now()
	prior, resumed, err := s.settle(ctx, m.Scope)
	if err != nil {
		return Manifest{}, err
	}
	if resumed && prior.CheckRepo && prior.RepoID == m.RepositoryID && prior.Expected == expected {
		current, err := s.LoadRepository(ctx, m.Scope, m.RepositoryID)
		if err != nil {
			return Manifest{}, err
		}
		if repositoryManifestSame(current, Manifest{Metadata: m.Metadata, Files: files}) {
			return current, nil
		}
		expected = current.Generation
	}
	var published Metadata
	err = s.publish(ctx, m.Scope, true, m.RepositoryID, expected, publishOpts{}, func(txn *badger.Txn) ([]layerOp, []layerKV, error) {
		var sets []layerKV
		if m.ParentScope != "" {
			parent, err := repositoryState(txn, m.ParentScope, m.RepositoryID)
			if err != nil {
				return nil, nil, err
			}
			if parent.Generation > 0 {
				if parent.ParentScope != "" {
					return nil, nil, errors.New("dirty layers require a committed parent")
				}
				// Touch the parent's record without changing its contents. This
				// conflicts with concurrent expiry, preventing orphan children.
				data, err := encode(parent)
				if err != nil {
					return nil, nil, err
				}
				sets = append(sets, layerKV{Key: repositoryKey(parent.Scope, parent.RepositoryID), Val: data})
			} else {
				item, err := txn.Get(mainKey(m.RepositoryID))
				if err != nil {
					return nil, nil, fmt.Errorf("missing layer parent: %w", err)
				}
				var main MainState
				if err := item.Value(func(b []byte) error { return decode(b, &main) }); err != nil {
					return nil, nil, err
				}
				if main.Scope != m.ParentScope {
					return nil, nil, errors.New("missing committed parent")
				}
			}
		}
		combined, err := metadata(txn, m.Scope)
		if err != nil {
			return nil, nil, err
		}
		old, err := repositoryState(txn, m.Scope, m.RepositoryID)
		if err != nil {
			return nil, nil, err
		}
		if old.Generation != expected {
			return nil, nil, ErrGeneration
		}
		if combined.Generation == ^uint64(0) || old.Generation == ^uint64(0) {
			return nil, nil, errors.New("layer generation overflow")
		}
		// Preserve a legacy repository's revision before the combined generation
		// changes; existing files can keep their legacy identity fallback.
		if combined.Generation > 0 && !combined.Partitioned {
			key := repositoryKey(m.Scope, combined.RepositoryID)
			if _, err := txn.Get(key); errors.Is(err, badger.ErrKeyNotFound) {
				data, err := encode(RepositoryState{Metadata: combined})
				if err != nil {
					return nil, nil, err
				}
				sets = append(sets, layerKV{Key: key, Val: data})
			} else if err != nil {
				return nil, nil, err
			}
		}
		live, err := readLiveFiles(ctx, txn, m.Scope)
		if err != nil {
			return nil, nil, err
		}
		if err := scanFiles(ctx, txn, m.Scope, func(p string, f File) error {
			if FileRepository(combined, f) != m.RepositoryID {
				if _, ok := values[p]; ok {
					return fmt.Errorf("manifest path %q belongs to another repository", p)
				}
			}
			return nil
		}); err != nil {
			return nil, nil, err
		}
		// Keep other repositories' entries. Replace only this repository's paths.
		next := map[string][]byte{}
		for p, data := range live {
			var f File
			if err := decode(data, &f); err != nil {
				return nil, nil, err
			}
			if FileRepository(combined, f) != m.RepositoryID {
				next[p] = data
			}
		}
		for p, data := range values {
			next[p] = data
		}
		published = m.Metadata
		published.Generation = combined.Generation + 1
		old.Metadata = published
		old.LastUsed = time.Now().UTC()
		data, err := encode(old)
		if err != nil {
			return nil, nil, err
		}
		sets = append(sets, layerKV{Key: repositoryKey(m.Scope, m.RepositoryID), Val: data})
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
			return nil, nil, err
		}
		sets = append(sets, layerKV{Key: metaKey(m.Scope), Val: data})
		return fileOps(live, next), sets, nil
	})
	if err != nil {
		return Manifest{}, err
	}
	if timingsOn {
		fmt.Fprintf(os.Stderr, "layer publish scope=%s files=%d validate=%dms publish=%dms total=%dms\n",
			m.Scope, len(files), validateDur.Milliseconds(), time.Since(publishStart).Milliseconds(), time.Since(started).Milliseconds())
	}
	return Manifest{Metadata: published, Files: files}, nil
}

func repositoryManifestSame(got, want Manifest) bool {
	a, b := got.Metadata, want.Metadata
	a.Generation, b.Generation = 0, 0
	a.Partitioned, b.Partitioned = false, false
	if a != b || len(got.Files) != len(want.Files) {
		return false
	}
	for p, f := range want.Files {
		gf := got.Files[p]
		gf.RepositoryID, f.RepositoryID = "", ""
		if gf != f {
			return false
		}
	}
	return true
}
