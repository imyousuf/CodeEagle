package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/dgraph-io/badger/v4"
	"strings"
)

// The permanent marker prevents legacy resurrection even if an expired
// manifest is removed. Family is a durable cleanup cursor; deleting rows and
// moving the cursor is atomic. Cleanup never changes the visible generation.
type retiredScope struct {
	Family   int
	Complete bool
}

func retiredKey(scope string) []byte { return []byte("retired-scope\x00" + scope + "\x00") }

func (s *BranchStore) HasPendingRetirements(ctx context.Context) (bool, error) {
	active := false
	err := s.read(ctx, func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		p := []byte("retired-scope\x00")
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var state retiredScope
			if err := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &state) }); err != nil {
				return err
			}
			if !state.Complete {
				active = true
				break
			}
		}
		return nil
	})
	return active, err
}
func retiredFamilies(scope string) [][]byte {
	return [][]byte{[]byte(prefixNode + scope + ":"), []byte(prefixEdge + scope + ":"), []byte(prefixIdxType + scope + ":"), []byte(prefixIdxFile + scope + ":"), []byte(prefixIdxPkg + scope + ":"), []byte(prefixIdxEdge + scope + ":"), []byte(prefixIdxReverseEdge + scope + ":"), []byte(prefixIdxRole + scope + ":"), fileIndexKey(prefixRef, scope), fileIndexKey(prefixSym, scope), fileIndexKey(prefixOwner, scope), sharedKey("sn", scope), sharedKey("sf", scope), sharedKey("se", scope), sharedKey("ef", scope)}
}

// CleanupRetiredLayers performs at most limit key deletions, in independent
// short transactions. Call only in the owner's background lane. Restart needs
// no in-memory state: the next run discovers persisted retirement cursors.
func (s *BranchStore) CleanupRetiredLayers(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	if err := s.waitSearchWrites(ctx); err != nil {
		return 0, err
	}
	limit = min(limit, 1024)
	var scopes []string
	err := s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		p := []byte("retired-scope\x00")
		for it.Seek(p); it.ValidForPrefix(p) && len(scopes) < limit; it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var state retiredScope
			if err := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &state) }); err != nil {
				return err
			}
			if !state.Complete {
				scopes = append(scopes, strings.TrimSuffix(string(it.Item().Key()[len(p):]), "\x00"))
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, scope := range scopes {
		if removed >= limit {
			break
		}
		budget := min(limit-removed, 64)
		for {
			count := 0
			err = s.db.Update(func(txn *badger.Txn) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				item, err := txn.Get(retiredKey(scope))
				if err != nil {
					return err
				}
				var state retiredScope
				if err := item.Value(func(b []byte) error { return json.Unmarshal(b, &state) }); err != nil {
					return err
				}
				if state.Complete {
					return nil
				}
				families := retiredFamilies(scope)
				var keys [][]byte
				for state.Family < len(families) && len(keys) < budget {
					p := families[state.Family]
					options := badger.DefaultIteratorOptions
					options.PrefetchValues = false
					it := txn.NewIterator(options)
					it.Seek(p)
					for it.ValidForPrefix(p) && len(keys) < budget {
						if err := ctx.Err(); err != nil {
							it.Close()
							return err
						}
						keys = append(keys, it.Item().KeyCopy(nil))
						it.Next()
					}
					exhausted := !it.ValidForPrefix(p)
					it.Close()
					if exhausted {
						state.Family++
					}
				}
				for _, key := range keys {
					if err := (fileMutation{key: key, remove: true}).apply(txn); err != nil {
						return err
					}
				}
				state.Complete = state.Family == len(families)
				data, err := json.Marshal(state)
				if err != nil {
					return err
				}
				if err := txn.Set(retiredKey(scope), data); err != nil {
					return err
				}
				count = len(keys)
				return nil
			})
			if errors.Is(err, badger.ErrTxnTooBig) && budget > 1 {
				budget = max(1, budget/2)
				continue
			}
			if err != nil {
				return removed, err
			}
			removed += count
			if count == 0 || removed >= limit {
				break
			}
			budget = min(limit-removed, 64)
		}
	}
	return removed, nil
}
