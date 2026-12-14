package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func sharedEdgeContributors(txn *badger.Txn, scope, id string) (map[string]*graph.Edge, error) {
	cs := map[string]*graph.Edge{}
	prefix := sharedKey("se", scope, id)
	it := txn.NewIterator(badger.DefaultIteratorOptions)
	defer it.Close()
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		path := strings.TrimSuffix(string(it.Item().Key()[len(prefix):]), "\x00")
		var e graph.Edge
		if err := it.Item().Value(func(data []byte) error { return json.Unmarshal(data, &e) }); err != nil {
			return nil, err
		}
		cs[path] = &e
	}
	return cs, nil
}

func sharedEdgeKeys(scope string, e *graph.Edge) [][]byte {
	return [][]byte{edgeKey(scope, e.ID), indexEdgeKey(scope, e.SourceID, e.Type, e.ID), indexReverseEdgeKey(scope, e.TargetID, e.Type, e.ID), fileIndexKey(prefixOwner, scope, e.Properties[PropOwnerPath], e.ID)}
}

func (s *BranchStore) sharedEdgeMutations(ctx context.Context, txn *badger.Txn, files map[string][]*graph.Edge) ([]fileMutation, error) {
	var out []fileMutation
	touched := map[string]bool{}
	added := map[string]map[string]*graph.Edge{}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		prefix := sharedKey("ef", s.writeBranch, path)
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			id := strings.TrimSuffix(string(it.Item().Key()[len(prefix):]), "\x00")
			touched[id] = true
			out = append(out, fileMutation{key: it.Item().KeyCopy(nil), remove: true}, fileMutation{key: sharedKey("se", s.writeBranch, id, path), remove: true})
		}
		it.Close()
		for _, e := range files[path] {
			touched[e.ID] = true
			if added[e.ID] == nil {
				added[e.ID] = map[string]*graph.Edge{}
			}
			added[e.ID][path] = e
		}
	}
	for _, id := range slices.Sorted(maps.Keys(touched)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cs, err := sharedEdgeContributors(txn, s.writeBranch, id)
		if err != nil {
			return nil, err
		}
		for path := range cs {
			if _, ok := files[path]; ok {
				delete(cs, path)
			}
		}
		for _, path := range slices.Sorted(maps.Keys(added[id])) {
			e := edgeWithOwner(added[id][path], path)
			cs[path] = e
			data, err := json.Marshal(e)
			if err != nil {
				return nil, err
			}
			out = append(out, fileMutation{key: sharedKey("se", s.writeBranch, id, path), value: data}, fileMutation{key: sharedKey("ef", s.writeBranch, path, id)})
		}
		old, err := getEdgeInTxn(txn, s.writeBranch, id)
		if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
			return nil, err
		}
		if old != nil {
			for _, key := range sharedEdgeKeys(s.writeBranch, old) {
				out = append(out, fileMutation{key: key, remove: true})
			}
		}
		if len(cs) == 0 {
			continue
		}
		first := slices.Sorted(maps.Keys(cs))[0]
		copy := edgeWithOwner(cs[first], first)
		copy.Properties[parserShared] = "true"
		data, err := json.Marshal(copy)
		if err != nil {
			return nil, err
		}
		// The edge row is written below with its value; only index rows are empty.
		for _, key := range sharedEdgeKeys(s.writeBranch, copy)[1:] {
			out = append(out, fileMutation{key: key})
		}
		out = append(out, fileMutation{key: edgeKey(s.writeBranch, id), value: data})
	}
	return out, nil
}
