package embedded

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

const degreePrefix = "idx:degree\x00"
const validDegreePrefix = "idx:valid-degree\x00"
const degreeSchemaKey = "lookup-degree-schema\x00v2"

// DegreeCounts returns exact physical degrees without decoding edges. A false
// ready value asks the caller to use visible-edge resolution: summing physical
// counts across scopes would double-count shadowed edges or ignore layer masks.
func (s *BranchStore) DegreeCounts(ctx context.Context, ids []string) ([]int, bool, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	ready, err := s.indexReady(ctx, degreeSchemaKey)
	if err != nil || !ready || len(s.readBranches) != 1 {
		return nil, false, err
	}
	active, err := s.HasLayers(ctx)
	if err != nil || active {
		return nil, false, err
	}
	counts := make([]int, len(ids))
	err = s.read(ctx, func(txn *badger.Txn) error {
		for i, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := storedDegree(txn, s.readBranches[0], id)
			if err != nil {
				return err
			}
			counts[i] = int(n)
		}
		return nil
	})
	return counts, err == nil, err
}

func storedDegree(txn *badger.Txn, scope, id string) (uint64, error) {
	return storedDegreeKind(txn, scope, id, false)
}
func storedDegreeKind(txn *badger.Txn, scope, id string, valid bool) (uint64, error) {
	prefix := degreePrefix
	if valid {
		prefix = validDegreePrefix
	}
	item, err := txn.Get(fileIndexKey(prefix, scope, id))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n uint64
	err = item.Value(func(v []byte) error {
		if len(v) != 8 {
			return fmt.Errorf("invalid degree for %s/%s", scope, id)
		}
		n = binary.BigEndian.Uint64(v)
		return nil
	})
	return n, err
}

func changeDegree(txn *badger.Txn, scope, id string, delta int64) error {
	return changeDegreeKind(txn, scope, id, delta, false)
}
func changeDegreeKind(txn *badger.Txn, scope, id string, delta int64, valid bool) error {
	n, err := storedDegreeKind(txn, scope, id, valid)
	if err != nil {
		return err
	}
	if delta < 0 && n < uint64(-delta) {
		return fmt.Errorf("degree underflow for %s/%s", scope, id)
	}
	before := n
	n = uint64(int64(n) + delta)
	ordinal, err := searchNumber(txn, searchKey("id", scope, id))
	if err != nil {
		return err
	}
	if ordinal != 0 {
		kind := "degree-bit"
		if valid {
			kind = "valid-degree-bit"
		}
		if err := updateSearchDegreeKind(txn, scope, ordinal, before, n, kind); err != nil {
			return err
		}
	}
	prefix := degreePrefix
	if valid {
		prefix = validDegreePrefix
	}
	key := fileIndexKey(prefix, scope, id)
	if n == 0 {
		return txn.Delete(key)
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], n)
	return txn.Set(key, buf[:])
}

// Self-edges count once, matching GetEdges' forward/reverse ID deduplication.
func changeEdgeDegrees(txn *badger.Txn, scope string, e *graph.Edge, delta int64) error {
	if err := changeDegree(txn, scope, e.SourceID, delta); err != nil {
		return err
	}
	if e.TargetID != e.SourceID {
		return changeDegree(txn, scope, e.TargetID, delta)
	}
	return nil
}

// All physical edge writes use this hook in the same transaction as the edge.
func indexDegreeMutation(txn *badger.Txn, key, value []byte, remove bool) error {
	if !strings.HasPrefix(string(key), prefixEdge) {
		return nil
	}
	var old graph.Edge
	item, err := txn.Get(key)
	if err == nil {
		err = item.Value(func(v []byte) error { return json.Unmarshal(v, &old) })
	}
	if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return fmt.Errorf("decode old degree edge %q: %w", key, err)
	}
	var next graph.Edge
	if !remove {
		if err := json.Unmarshal(value, &next); err != nil {
			return fmt.Errorf("decode new degree edge %q: %w", key, err)
		}
	}
	id := next.ID
	if remove {
		id = old.ID
	}
	if id == "" {
		return nil
	}
	scope := strings.TrimSuffix(strings.TrimPrefix(string(key), prefixEdge), ":"+id)
	if old.ID != "" {
		if err := changeValidEdgeDegree(txn, scope, &old, -1); err != nil {
			return err
		}
		if err := changeEdgeDegrees(txn, scope, &old, -1); err != nil {
			return err
		}
	}
	if !remove {
		if err := changeValidEdgeDegree(txn, scope, &next, 1); err != nil {
			return err
		}
		return changeEdgeDegrees(txn, scope, &next, 1)
	}
	return nil
}

// A restart rebuilds only derived rows. At most 128 edges are decoded at once;
// the completion marker is written after the last transaction commits.
func backfillDegrees(db *badger.DB) error {
	defer upgradeTiming("degrees")()
	err := db.View(func(txn *badger.Txn) error { _, err := txn.Get([]byte(degreeSchemaKey)); return err })
	if err == nil {
		return nil
	}
	if !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	wb := db.NewWriteBatch()
	wb.SetMaxPendingTxns(1)
	defer wb.Cancel()
	err = db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()
		for _, family := range []string{degreePrefix, validDegreePrefix} {
			prefix := []byte(family)
			for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
				if err := wb.Delete(it.Item().KeyCopy(nil)); err != nil {
					return err
				}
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
	// During the initial search upgrade no degree bit columns are readable
	// yet. Count edges in bounded batches and let the node pass emit columns.
	searchReady := false
	if err := db.View(func(txn *badger.Txn) error {
		_, err := txn.Get([]byte(searchSchemaKey))
		searchReady = err == nil
		if errors.Is(err, badger.ErrKeyNotFound) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	if !searchReady {
		if err := backfillDegreeCounts(db); err != nil {
			return err
		}
		return db.Update(func(txn *badger.Txn) error { return txn.Set([]byte(degreeSchemaKey), []byte{1}) })
	}
	type scopedEdge struct {
		scope string
		edge  graph.Edge
	}
	batch := make([]scopedEdge, 0, 128)
	flush := func() error {
		err := db.Update(func(txn *badger.Txn) error {
			for _, e := range batch {
				if err := changeEdgeDegrees(txn, e.scope, &e.edge, 1); err != nil {
					return err
				}
				if err := changeValidEdgeDegree(txn, e.scope, &e.edge, 1); err != nil {
					return err
				}
			}
			return nil
		})
		clear(batch)
		batch = batch[:0]
		return err
	}
	err = db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		prefix := []byte(prefixEdge)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			var e graph.Edge
			if err := it.Item().Value(func(v []byte) error { return json.Unmarshal(v, &e) }); err != nil {
				return err
			}
			scope := strings.TrimSuffix(strings.TrimPrefix(string(it.Item().Key()), prefixEdge), ":"+e.ID)
			batch = append(batch, scopedEdge{scope, e})
			if len(batch) == cap(batch) {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		return flush()
	})
	if err != nil {
		return err
	}
	return db.Update(func(txn *badger.Txn) error { return txn.Set([]byte(degreeSchemaKey), []byte{1}) })
}
