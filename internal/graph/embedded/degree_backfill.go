package embedded

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"strings"
)

// The initial upgrade writes scalar counts once per bounded aggregation
// window, rather than modifying a transaction for every edge endpoint.
func backfillDegreeCounts(db *badger.DB) error {
	type endpoint struct {
		scope, id string
		valid     bool
	}
	counts := map[endpoint]uint64{}
	flush := func() error {
		wb := db.NewWriteBatch()
		wb.SetMaxPendingTxns(1)
		defer wb.Cancel()
		err := db.View(func(txn *badger.Txn) error {
			for e, delta := range counts {
				n, err := storedDegreeKind(txn, e.scope, e.id, e.valid)
				if err != nil {
					return err
				}
				prefix := degreePrefix
				if e.valid {
					prefix = validDegreePrefix
				}
				var data [8]byte
				binary.BigEndian.PutUint64(data[:], n+delta)
				if err := wb.Set(fileIndexKey(prefix, e.scope, e.id), data[:]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if err := wb.Flush(); err != nil {
			return err
		}
		clear(counts)
		return nil
	}
	err := db.View(func(txn *badger.Txn) error {
		present := map[endpoint]bool{}
		exists := func(scope, id string) (bool, error) {
			key := endpoint{scope: scope, id: id}
			if value, ok := present[key]; ok {
				return value, nil
			}
			_, err := txn.Get(nodeKey(scope, id))
			if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
				return false, err
			}
			if len(present) >= 8192 {
				clear(present)
			}
			present[key] = err == nil
			return err == nil, nil
		}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchSize = 16
		it := txn.NewIterator(opts)
		defer it.Close()
		prefix := []byte(prefixEdge)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			var edge graph.Edge
			if err := it.Item().Value(func(data []byte) error { return json.Unmarshal(data, &edge) }); err != nil {
				return err
			}
			scope := strings.TrimSuffix(strings.TrimPrefix(string(it.Item().Key()), prefixEdge), ":"+edge.ID)
			source, err := exists(scope, edge.SourceID)
			if err != nil {
				return err
			}
			target, err := exists(scope, edge.TargetID)
			if err != nil {
				return err
			}
			counts[endpoint{scope, edge.SourceID, false}]++
			if edge.SourceID != edge.TargetID {
				counts[endpoint{scope, edge.TargetID, false}]++
			}
			if source && target {
				counts[endpoint{scope, edge.SourceID, true}]++
				if edge.SourceID != edge.TargetID {
					counts[endpoint{scope, edge.TargetID, true}]++
				}
			}
			if len(counts) >= 4096 {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		return flush()
	})
	return err
}
