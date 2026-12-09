// Package layers persists sparse manifests and builds immutable parser indexes.
// Graph masking and cross-file edge resolution are consumers of this package.
package layers

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
)

type File struct {
	// Empty identifies legacy entries using Metadata.RepositoryID.
	RepositoryID                    string
	Blob, ParserVersion, ConfigHash string
	Deleted                         bool
}
type Metadata struct {
	Scope, RepositoryID, BaseCommit, HeadCommit string
	ParentScope                                 string
	ConfigHash                                  string
	PathPrefix, PreviousPrefix                  string
	PrefixChanged                               bool
	// RetryPaths is a JSON array so metadata remains comparable for view caches.
	RetryPaths  string
	Generation  uint64
	Partitioned bool
}
type Manifest struct {
	Metadata
	Files map[string]File
}

// Backend uses the owning graph store's snapshot and publication paths. The
// cache is shared by all builders using this backend; it owns no DB handle.
type Backend interface {
	Read(context.Context, func(*badger.Txn) error) error
	Update(context.Context, string, func(*badger.Txn) error) error
	Cache() *parsecache.Cache
}
type Store struct{ backend Backend }

func NewStore(b Backend) *Store { return &Store{backend: b} }

var ErrGeneration = errors.New("layer generation changed")

func validScope(scope string) error {
	if scope == "" || strings.ContainsAny(scope, ":\x00") {
		return errors.New("layer scope must be nonempty and colon/NUL-free")
	}
	return nil
}
func prefix(scope string) []byte  { return []byte("m\x00" + scope + "\x00") }
func metaKey(scope string) []byte { return []byte("lm\x00" + scope + "\x00") }
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	err := gob.NewEncoder(&b).Encode(v)
	return b.Bytes(), err
}
func decode(data []byte, v any) error { return gob.NewDecoder(bytes.NewReader(data)).Decode(v) }
func metadata(txn *badger.Txn, scope string) (Metadata, error) {
	m := Metadata{Scope: scope}
	item, err := txn.Get(metaKey(scope))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	err = item.Value(func(b []byte) error { return decode(b, &m) })
	return m, err
}
func (s *Store) Metadata(ctx context.Context, scope string) (Metadata, error) {
	if err := validScope(scope); err != nil {
		return Metadata{}, err
	}
	var m Metadata
	err := s.backend.Read(ctx, func(txn *badger.Txn) error { var err error; m, err = metadata(txn, scope); return err })
	return m, err
}
func (s *Store) Load(ctx context.Context, scope string) (Manifest, error) {
	m := Manifest{Files: map[string]File{}}
	if err := validScope(scope); err != nil {
		return m, err
	}
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		var err error
		m.Metadata, err = metadata(txn, scope)
		if err != nil {
			return err
		}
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
			m.Files[string(it.Item().Key()[len(p):])] = f
		}
		return nil
	})
	return m, err
}
func CacheKey(m Metadata, path string, f File) parsecache.Key {
	return parsecache.Key{RepositoryID: FileRepository(m, f), ParserVersion: f.ParserVersion, ConfigHash: f.ConfigHash, Path: path, Blob: f.Blob}
}

func FileRepository(m Metadata, f File) string {
	if f.RepositoryID != "" {
		return f.RepositoryID
	}
	return m.RepositoryID
}

// Replace publishes the entire manifest atomically, or leaves it unchanged.
// expected=0 creates a layer. Oversized transactions fail rather than exposing
// a partial manifest. No materialized graph nodes or graph indexes are written.
func (s *Store) Replace(ctx context.Context, m Manifest, expected uint64) (Manifest, error) {
	if err := validScope(m.Scope); err != nil {
		return Manifest{}, err
	}
	if m.RepositoryID == "" || strings.ContainsRune(m.RepositoryID, 0) {
		return Manifest{}, errors.New("invalid repository identity")
	}
	values := map[string][]byte{}
	for path, f := range m.Files {
		if path == "" || strings.ContainsRune(path, 0) {
			return Manifest{}, errors.New("invalid manifest path")
		}
		if f.Deleted {
			if f.Blob != "" || f.ParserVersion != "" || f.ConfigHash != "" {
				return Manifest{}, errors.New("tombstone carries cache identity")
			}
		} else {
			if _, err := CacheKey(m.Metadata, path, f).Bytes(); err != nil {
				return Manifest{}, err
			}
			if _, hit, err := s.backend.Cache().Get(ctx, CacheKey(m.Metadata, path, f)); err != nil {
				return Manifest{}, err
			} else if !hit {
				return Manifest{}, fmt.Errorf("missing parse artifact for %q", path)
			}
		}
		value, err := encode(f)
		if err != nil {
			return Manifest{}, err
		}
		values[path] = value
	}
	var published Metadata
	err := s.backend.Update(ctx, m.Scope, func(txn *badger.Txn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		old, err := metadata(txn, m.Scope)
		if err != nil {
			return err
		}
		if old.Generation != expected {
			return ErrGeneration
		}
		// Once a scope uses repository partitions, whole-scope replacement
		// would erase unrelated repositories. Use ReplaceRepository instead.
		itRepo := txn.NewIterator(badger.DefaultIteratorOptions)
		pRepo := []byte("lr\x00" + m.Scope + "\x00")
		itRepo.Seek(pRepo)
		partitioned := itRepo.ValidForPrefix(pRepo)
		itRepo.Close()
		if old.Partitioned || partitioned {
			return errors.New("partitioned manifest requires ReplaceRepository")
		}
		if old.Generation > 0 && old.RepositoryID != m.RepositoryID {
			return errors.New("layer belongs to another repository")
		}
		if old.Generation == ^uint64(0) {
			return errors.New("layer generation overflow")
		}
		p := prefix(m.Scope)
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = p
		it := txn.NewIterator(opts)
		var keys [][]byte
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			keys = append(keys, it.Item().KeyCopy(nil))
		}
		it.Close()
		for _, k := range keys {
			if err := txn.Delete(k); err != nil {
				return err
			}
		}
		for path, value := range values {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := txn.Set(append(prefix(m.Scope), []byte(path)...), value); err != nil {
				return err
			}
		}
		published = m.Metadata
		published.Generation = old.Generation + 1
		data, err := encode(published)
		if err != nil {
			return err
		}
		return txn.Set(metaKey(m.Scope), data)
	})
	if err != nil {
		return Manifest{}, err
	}
	// Return an independent value, so callers cannot mutate a published builder.
	out := Manifest{Metadata: published, Files: map[string]File{}}
	for p, f := range m.Files {
		out.Files[p] = f
	}
	return out, nil
}
