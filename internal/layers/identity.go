package layers

import (
	"context"
	"github.com/dgraph-io/badger/v4"
	"strings"
)

// RewriteIdentity rewrites only storage identity fields, never source text,
// paths, blob hashes, parser versions, or graph node IDs. Publication journals
// must be recovered before calling it.
func RewriteIdentity(key, value []byte, old, next string, scope func(string) string) ([]byte, []byte, error) {
	p := strings.Split(string(key), "\x00")
	if len(p) < 2 {
		return key, value, nil
	}
	repo := func(s string) string {
		if s == old {
			return next
		}
		return s
	}
	meta := func(m *Metadata) {
		m.RepositoryID = repo(m.RepositoryID)
		m.Scope = scope(m.Scope)
		m.ParentScope = scope(m.ParentScope)
	}
	var v any
	switch p[0] {
	case "pc":
		p[1] = repo(p[1])
	case "mi":
		p[1] = repo(p[1])
		var m MainState
		if err := decode(value, &m); err != nil {
			return nil, nil, err
		}
		m.RepositoryID = repo(m.RepositoryID)
		m.Scope = scope(m.Scope)
		v = m
	case "mf", "m":
		if p[0] == "mf" {
			p[1] = repo(p[1])
		} else {
			p[1] = scope(p[1])
		}
		var f File
		if err := decode(value, &f); err != nil {
			return nil, nil, err
		}
		f.RepositoryID = repo(f.RepositoryID)
		v = f
	case "lm":
		p[1] = scope(p[1])
		var m Metadata
		if err := decode(value, &m); err != nil {
			return nil, nil, err
		}
		meta(&m)
		v = m
	case "lr":
		if len(p) < 3 {
			return key, value, nil
		}
		p[1] = scope(p[1])
		p[2] = repo(p[2])
		var m RepositoryState
		if err := decode(value, &m); err != nil {
			return nil, nil, err
		}
		meta(&m.Metadata)
		v = m
	default:
		return key, value, nil
	}
	if v != nil {
		b, err := encode(v)
		if err != nil {
			return nil, nil, err
		}
		value = b
	}
	return []byte(strings.Join(p, "\x00")), value, nil
}

// MainStates enumerates the small repository catalog, not the file inventory.
func (s *Store) MainStates() ([]MainState, error) {
	var out []MainState
	err := s.backend.Read(context.Background(), func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		p := []byte("mi\x00")
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			var m MainState
			if err := it.Item().Value(func(b []byte) error { return decode(b, &m) }); err != nil {
				return err
			}
			out = append(out, m)
		}
		return nil
	})
	return out, err
}
