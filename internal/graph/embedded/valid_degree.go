package embedded

import (
	"errors"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func edgeEndpointsPresent(txn *badger.Txn, scope string, e *graph.Edge, override string, present bool) (bool, error) {
	for _, id := range []string{e.SourceID, e.TargetID} {
		if override != "" && id == override {
			if !present {
				return false, nil
			}
			continue
		}
		if _, err := txn.Get(nodeKey(scope, id)); err != nil {
			if errors.Is(err, badger.ErrKeyNotFound) {
				return false, nil
			}
			return false, err
		}
	}
	return true, nil
}
func changeValidEndpoints(txn *badger.Txn, scope string, e *graph.Edge, delta int64) error {
	if err := changeDegreeKind(txn, scope, e.SourceID, delta, true); err != nil {
		return err
	}
	if e.SourceID != e.TargetID {
		return changeDegreeKind(txn, scope, e.TargetID, delta, true)
	}
	return nil
}
func changeValidEdgeDegree(txn *badger.Txn, scope string, e *graph.Edge, delta int64) error {
	valid, err := edgeEndpointsPresent(txn, scope, e, "", false)
	if err != nil || !valid {
		return err
	}
	return changeValidEndpoints(txn, scope, e, delta)
}
func changeEndpointPresence(txn *badger.Txn, scope, id string, present bool) error {
	// Most newly parsed nodes have no incident edges. Avoid opening index
	// iterators in that case: Badger sorts pending writes for each iterator,
	// making a large file replacement quadratic even when no edges exist.
	if _, err := txn.Get([]byte(degreeSchemaKey)); err == nil {
		degree, err := storedDegree(txn, scope, id)
		if err != nil {
			return err
		}
		if degree == 0 {
			return nil
		}
	} else if !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	seen := map[string]bool{}
	for _, family := range []string{prefixIdxEdge, prefixIdxReverseEdge} {
		ids, err := scanIndexPrefix(txn, buildEdgeIndexPrefix(family, scope, id, ""))
		if err != nil {
			return err
		}
		for _, edgeID := range ids {
			if seen[edgeID] {
				continue
			}
			seen[edgeID] = true
			e, err := getEdgeInTxn(txn, scope, edgeID)
			if errors.Is(err, badger.ErrKeyNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			before, err := edgeEndpointsPresent(txn, scope, e, "", false)
			if err != nil {
				return err
			}
			after, err := edgeEndpointsPresent(txn, scope, e, id, present)
			if err != nil {
				return err
			}
			if before != after {
				delta := int64(-1)
				if after {
					delta = 1
				}
				if err := changeValidEndpoints(txn, scope, e, delta); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
