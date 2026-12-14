package embedded

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// A shared node's surviving source can differ from its physical canonical
// source. Index every contributor, but resolve visibility before filtering.
func sharedLookupKeys(key []byte, n *graph.Node) [][]byte {
	parts := strings.SplitN(strings.TrimPrefix(string(key), "sn\x00"), "\x00", 3)
	if len(parts) != 3 {
		return nil
	}
	owner := strings.TrimSuffix(parts[2], "\x00")
	keys := lookupNodeKeys(parts[0], n)
	for kind, values := range layers.SearchLookupValues(n) {
		for _, value := range values {
			keys = append(keys, fileIndexKey(lookupPrefix, parts[0], kind, value, n.ID))
		}
	}
	for j := range keys {
		keys[j] = append(keys[j], []byte(owner+"\x00")...)
	}
	return keys
}
func indexSharedMutation(txn *badger.Txn, key, value []byte, remove bool) error {
	if !strings.HasPrefix(string(key), "sn\x00") {
		return nil
	}
	item, err := txn.Get(key)
	if err == nil {
		var old graph.Node
		if err := item.Value(func(v []byte) error { return json.Unmarshal(v, &old) }); err != nil {
			return err
		}
		for _, k := range sharedLookupKeys(key, &old) {
			if err := txn.Delete(k); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	if !remove {
		var n graph.Node
		if err := json.Unmarshal(value, &n); err != nil {
			return err
		}
		for _, k := range sharedLookupKeys(key, &n) {
			if err := txn.Set(k, nil); err != nil {
				return err
			}
		}
	}
	return nil
}
func backfillSharedLookups(db *badger.DB) error {
	wb := db.NewWriteBatch()
	wb.SetMaxPendingTxns(1)
	defer wb.Cancel()
	err := db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		prefix := []byte("sn\x00")
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			var n graph.Node
			if err := it.Item().Value(func(v []byte) error { return json.Unmarshal(v, &n) }); err != nil {
				return err
			}
			for _, k := range sharedLookupKeys(it.Item().Key(), &n) {
				if err := wb.Set(k, nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return wb.Flush()
}
