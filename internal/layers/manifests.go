package layers

import (
	"context"
	"github.com/dgraph-io/badger/v4"
	"strings"
)

// Manifests enumerates live manifest roots for background cache maintenance.
// When called through a graph snapshot every load shares its transaction.
func (s *Store) Manifests(ctx context.Context) ([]Manifest, error) {
	var scopes []string
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		prefix := []byte("lm\x00")
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			key := string(it.Item().Key())
			scopes = append(scopes, strings.TrimSuffix(strings.TrimPrefix(key, "lm\x00"), "\x00"))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]Manifest, 0, len(scopes))
	for _, scope := range scopes {
		m, err := s.Load(ctx, scope)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}
