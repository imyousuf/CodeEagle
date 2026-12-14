package embedded

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/dgraph-io/badger/v4"
)

func backfillSearchOrder(ctx context.Context, db *badger.DB) error {
	defer upgradeTiming("order")()
	wb := db.NewWriteBatch()
	wb.SetMaxPendingTxns(1)
	defer wb.Cancel()
	err := db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		seq := txn.NewIterator(opts)
		var scopes []string
		base := searchKey("sequence")
		for seq.Seek(base); seq.ValidForPrefix(base); seq.Next() {
			scopes = append(scopes, strings.TrimSuffix(string(seq.Item().Key()[len(base):]), "\x00"))
		}
		seq.Close()
		for _, scope := range scopes {
			base := searchKey("id", scope)
			var build func(string) error
			build = func(prefix string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				it := txn.NewIterator(opts)
				key := append(append([]byte(nil), base...), prefix...)
				var entries []searchOrderEntry
				for it.Seek(key); it.ValidForPrefix(key) && len(entries) <= searchOrderLeafSize; it.Next() {
					id := strings.TrimSuffix(string(it.Item().Key()[len(base):]), "\x00")
					var ordinal uint64
					err := it.Item().Value(func(data []byte) error {
						if len(data) != 8 {
							return fmt.Errorf("invalid search ordinal")
						}
						ordinal = binary.BigEndian.Uint64(data)
						return nil
					})
					if err != nil {
						it.Close()
						return err
					}
					entries = append(entries, searchOrderEntry{id, ordinal})
				}
				if len(entries) <= searchOrderLeafSize {
					it.Close()
					return writeSearchOrderLeaf(wb, scope, prefix, entries)
				}
				if err := wb.Set(orderDataKey(scope, prefix), []byte{0}); err != nil {
					it.Close()
					return err
				}
				if err := wb.Delete(orderSetKey(scope, prefix)); err != nil {
					it.Close()
					return err
				}
				var children []byte
				for it.Seek(key); it.ValidForPrefix(key); {
					child := it.Item().Key()[len(key)]
					children = append(children, child)
					if child == 255 {
						break
					}
					next := append(append([]byte(nil), key...), child+1)
					it.Seek(next)
				}
				it.Close()
				for _, child := range children {
					if err := build(prefix + string([]byte{child})); err != nil {
						return err
					}
				}
				return nil
			}
			if err := build(""); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return wb.Flush()
}

// Ordered leaves contain compressed ordinal sets in lexical node-ID order.
// Queries read only these compact sets, never per-node strings or payloads,
// until the exact requested prefix of matching ordinals has been selected.
const searchOrderLeafSize = 512

type searchOrderEntry struct {
	ID      string
	Ordinal uint64
}

func orderDataKey(scope, prefix string) []byte {
	return append(searchKey("order-data", scope), prefix...)
}
func orderSetKey(scope, prefix string) []byte {
	return append(searchKey("order-set", scope), prefix...)
}
func orderChild(id string, depth int) byte {
	if depth == len(id) {
		return 0
	}
	return id[depth]
}

type orderWriter interface {
	Set([]byte, []byte) error
	Delete([]byte) error
}

func writeSearchOrderLeaf(txn orderWriter, scope, prefix string, entries []searchOrderEntry) error {
	if len(entries) == 0 {
		if err := txn.Delete(orderDataKey(scope, prefix)); err != nil {
			return err
		}
		return txn.Delete(orderSetKey(scope, prefix))
	}
	if len(entries) > searchOrderLeafSize {
		if err := txn.Set(orderDataKey(scope, prefix), []byte{0}); err != nil {
			return err
		}
		if err := txn.Delete(orderSetKey(scope, prefix)); err != nil {
			return err
		}
		for start := 0; start < len(entries); {
			child := orderChild(entries[start].ID, len(prefix))
			end := start + 1
			for end < len(entries) && orderChild(entries[end].ID, len(prefix)) == child {
				end++
			}
			if err := writeSearchOrderLeaf(txn, scope, prefix+string([]byte{child}), entries[start:end]); err != nil {
				return err
			}
			start = end
		}
		return nil
	}
	// Version 2 is a compact write-side leaf. JSON decoding/encoding every
	// leaf on each insertion dominated large syncs under the race detector.
	data := []byte{2}
	for _, entry := range entries {
		data = binary.AppendUvarint(data, uint64(len(entry.ID)))
		data = append(data, entry.ID...)
		data = binary.AppendUvarint(data, entry.Ordinal)
	}
	if err := txn.Set(orderDataKey(scope, prefix), data); err != nil {
		return err
	}
	encoded := make([]byte, 0, len(entries)*2)
	previous := int64(0)
	for _, entry := range entries {
		encoded = binary.AppendVarint(encoded, int64(entry.Ordinal)-previous)
		previous = int64(entry.Ordinal)
	}
	return txn.Set(orderSetKey(scope, prefix), encoded)
}

func updateSearchOrder(txn *badger.Txn, scope, id string, ordinal uint64, remove bool) error {
	prefix := ""
	for {
		var entries []searchOrderEntry
		branch := false
		item, err := txn.Get(orderDataKey(scope, prefix))
		if err == nil {
			err = item.Value(func(data []byte) error {
				if len(data) == 1 && data[0] == 0 {
					branch = true
					return nil
				}
				var err error
				entries, err = decodeSearchOrderLeaf(data)
				return err
			})
		}
		if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
		if branch {
			if len(prefix) > len(id) {
				return fmt.Errorf("invalid search order branch")
			}
			prefix += string([]byte{orderChild(id, len(prefix))})
			continue
		}
		pos := sort.Search(len(entries), func(i int) bool { return entries[i].ID >= id })
		if pos < len(entries) && entries[pos].ID == id {
			if remove {
				entries = append(entries[:pos], entries[pos+1:]...)
			} else {
				entries[pos].Ordinal = ordinal
			}
		} else if !remove {
			entries = append(entries, searchOrderEntry{})
			copy(entries[pos+1:], entries[pos:])
			entries[pos] = searchOrderEntry{id, ordinal}
		}
		if err := writeSearchOrderLeaf(txn, scope, prefix, entries); err != nil {
			return err
		}
		if len(entries) == 0 {
			for len(prefix) > 0 {
				prefix = prefix[:len(prefix)-1]
				key := orderDataKey(scope, prefix)
				opts := badger.DefaultIteratorOptions
				opts.PrefetchValues = false
				it := txn.NewIterator(opts)
				it.Seek(append(append([]byte(nil), key...), 0))
				hasChildren := it.ValidForPrefix(key)
				it.Close()
				if hasChildren {
					break
				}
				if err := txn.Delete(key); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

func decodeSearchOrderLeaf(data []byte) ([]searchOrderEntry, error) {
	var entries []searchOrderEntry
	if len(data) == 0 || data[0] != 2 {
		// Existing schema-v2 indexes used JSON leaves; upgrade them lazily on
		// mutation. The query-side ordered ordinal encoding is unchanged.
		err := json.Unmarshal(data, &entries)
		return entries, err
	}
	data = data[1:]
	for len(data) > 0 {
		size, n := binary.Uvarint(data)
		if n <= 0 {
			return nil, fmt.Errorf("invalid order ID length")
		}
		data = data[n:]
		if size > uint64(len(data)) {
			return nil, fmt.Errorf("truncated order ID")
		}
		id := string(data[:int(size)])
		data = data[int(size):]
		ordinal, n := binary.Uvarint(data)
		if n <= 0 || ordinal == 0 {
			return nil, fmt.Errorf("invalid order ordinal")
		}
		data = data[n:]
		entries = append(entries, searchOrderEntry{id, ordinal})
	}
	return entries, nil
}

func selectSearchOrder(txn *badger.Txn, scope string, eligible map[uint64]searchBitmap, limit int) ([]uint64, error) {
	var out []uint64
	if limit <= 0 {
		return out, nil
	}
	opts := badger.DefaultIteratorOptions
	opts.Prefix = searchKey("order-set", scope)
	opts.PrefetchValues = false
	it := txn.NewIterator(opts)
	defer it.Close()
	for it.Seek(opts.Prefix); it.ValidForPrefix(opts.Prefix) && len(out) < limit; it.Next() {
		err := it.Item().Value(func(data []byte) error {
			ordinal := int64(0)
			for len(data) > 0 && len(out) < limit {
				delta, n := binary.Varint(data)
				if n <= 0 {
					return fmt.Errorf("invalid search order ordinal")
				}
				data = data[n:]
				ordinal += delta
				if ordinal <= 0 {
					return fmt.Errorf("invalid search order ordinal")
				}
				u := uint64(ordinal)
				if eligible[u/searchBlockSize].has(int(u % searchBlockSize)) {
					out = append(out, u)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
