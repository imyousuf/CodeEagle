package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

const parserShared = "parser_shared"

func sharedKey(family, scope string, parts ...string) []byte {
	return []byte(strings.Join(append([]string{family, scope}, parts...), "\x00") + "\x00")
}

func (s *BranchStore) sharedFileIDs(ctx context.Context, path string) (map[string]bool, error) {
	out := map[string]bool{}
	err := s.read(ctx, func(txn *badger.Txn) error {
		prefix := sharedKey("sf", s.writeBranch, path)
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			out[strings.TrimSuffix(string(it.Item().Key()[len(prefix):]), "\x00")] = true
		}
		return nil
	})
	return out, err
}

// Contributions are separate from graph nodes: sf is path -> IDs, sn is
// ID -> source-path -> parser value. One canonical node is materialized for
// postings and ordinary main reads. Lexical source order chooses its value.
func sharedContributors(txn *badger.Txn, scope, id string) (map[string]*graph.Node, error) {
	out := map[string]*graph.Node{}
	prefix := sharedKey("sn", scope, id)
	it := txn.NewIterator(badger.DefaultIteratorOptions)
	defer it.Close()
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		path := strings.TrimSuffix(string(it.Item().Key()[len(prefix):]), "\x00")
		var n graph.Node
		if err := it.Item().Value(func(data []byte) error { return json.Unmarshal(data, &n) }); err != nil {
			return nil, err
		}
		out[path] = &n
	}
	return out, nil
}

func (s *BranchStore) sharedMutations(ctx context.Context, txn *badger.Txn, files map[string][]*graph.Node) ([]fileMutation, error) {
	var out []fileMutation
	touched := map[string]bool{}
	added := map[string]map[string]*graph.Node{}
	paths := slices.Sorted(maps.Keys(files))
	for _, path := range paths {
		prefix := sharedKey("sf", s.writeBranch, path)
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			id := strings.TrimSuffix(string(it.Item().Key()[len(prefix):]), "\x00")
			touched[id] = true
			out = append(out, fileMutation{key: it.Item().KeyCopy(nil), remove: true}, fileMutation{key: sharedKey("sn", s.writeBranch, id, path), remove: true})
		}
		it.Close()
		for _, n := range files[path] {
			touched[n.ID] = true
			if added[n.ID] == nil {
				added[n.ID] = map[string]*graph.Node{}
			}
			added[n.ID][path] = n
		}
	}
	for _, id := range slices.Sorted(maps.Keys(touched)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		contributors, err := sharedContributors(txn, s.writeBranch, id)
		if err != nil {
			return nil, err
		}
		for path := range contributors {
			if _, changed := files[path]; changed {
				delete(contributors, path)
			}
		}
		for _, path := range slices.Sorted(maps.Keys(added[id])) {
			n := added[id][path]
			contributors[path] = n
			data, err := json.Marshal(n)
			if err != nil {
				return nil, err
			}
			out = append(out, fileMutation{key: sharedKey("sn", s.writeBranch, id, path), value: data}, fileMutation{key: sharedKey("sf", s.writeBranch, path, id)})
		}
		old, err := getNodeInTxn(txn, s.writeBranch, id)
		if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
			return nil, err
		}
		if old != nil {
			for _, key := range sharedNodeKeys(s.writeBranch, old) {
				out = append(out, fileMutation{key: key, remove: true})
			}
		}
		if len(contributors) == 0 {
			for _, prefix := range []string{prefixIdxEdge, prefixIdxReverseEdge} {
				for _, row := range scanIndexRows(txn, []byte(fmt.Sprintf("%s%s:%s:", prefix, s.writeBranch, id))) {
					eid := row.id
					e, err := getEdgeInTxn(txn, s.writeBranch, eid)
					if errors.Is(err, badger.ErrKeyNotFound) {
						// A row left by older code; its edge is already gone.
						out = append(out, fileMutation{key: row.key, remove: true})
						continue
					}
					if err != nil {
						return nil, err
					}
					for _, key := range [][]byte{edgeKey(s.writeBranch, eid), indexEdgeKey(s.writeBranch, e.SourceID, e.Type, eid), indexReverseEdgeKey(s.writeBranch, e.TargetID, e.Type, eid), fileIndexKey(prefixOwner, s.writeBranch, e.Properties[PropOwnerPath], eid)} {
						out = append(out, fileMutation{key: key, remove: true})
					}
				}
			}
			continue
		}
		first := slices.Sorted(maps.Keys(contributors))[0]
		copy := *contributors[first]
		copy.Properties = maps.Clone(copy.Properties)
		if copy.Properties == nil {
			copy.Properties = map[string]string{}
		}
		copy.Properties[parserShared] = "true"
		data, err := json.Marshal(&copy)
		if err != nil {
			return nil, err
		}
		for _, key := range sharedNodeKeys(s.writeBranch, &copy) {
			if string(key) == string(nodeKey(s.writeBranch, id)) {
				continue
			}
			out = append(out, fileMutation{key: key})
		}
		out = append(out, fileMutation{key: nodeKey(s.writeBranch, id), value: data})
	}
	return out, nil
}

func sharedNodeKeys(scope string, n *graph.Node) [][]byte {
	keys := [][]byte{nodeKey(scope, n.ID), indexTypeKey(scope, n.Type, n.ID)}
	if n.FilePath != "" {
		keys = append(keys, indexFileKey(scope, n.FilePath, n.ID))
	}
	if n.Package != "" {
		keys = append(keys, indexPkgKey(scope, n.Package, n.ID))
	}
	if role := nodeArchRole(n); role != "" {
		keys = append(keys, indexRoleKey(scope, role, n.ID))
	}
	return keys
}

// visibleNode selects a surviving contribution before filtering. Structural
// nodes have many source owners; their own FilePath is not a source owner.
func (v *maskedView) visibleNode(ctx context.Context, n *graph.Node, rank int) (*graph.Node, error) {
	scope := v.scopes[rank]
	if scope.index != nil && scope.index.Shared(n.ID) {
		for _, path := range scope.index.Sources(n.ID) {
			if v.visible(path, rank) {
				for _, candidate := range scope.index.FileNodes(path) {
					if candidate.ID == n.ID {
						return candidate, nil
					}
				}
			}
		}
		return nil, nil
	}
	if scope.index == nil && n.Properties[parserShared] == "true" {
		var result *graph.Node
		err := v.store.read(ctx, func(txn *badger.Txn) error {
			// One key-only reader per scope and snapshot. Most canonical
			// sources survive, so those candidates need no contributor decode.
			var it *badger.Iterator
			held, cached := ctx.Value(snapshotKey{}).(snapshotTxn)
			cached = cached && held.db == v.store.db
			if cached {
				it = held.sharedReaders[scope.name]
			}
			if it == nil {
				opts := badger.DefaultIteratorOptions
				opts.Prefix = sharedKey("sn", scope.name)
				opts.PrefetchValues = false
				it = txn.NewIterator(opts)
				if cached {
					held.sharedReaders[scope.name] = it
				} else {
					defer it.Close()
				}
			}
			prefix := sharedKey("sn", scope.name, n.ID)
			first := true
			for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				path := strings.TrimSuffix(string(it.Item().Key()[len(prefix):]), "\x00")
				if v.visible(path, rank) {
					if first {
						result = n
						return nil // retain main's derived card/enrichment properties
					}
					result = &graph.Node{}
					return it.Item().Value(func(data []byte) error { return json.Unmarshal(data, result) })
				}
				first = false
			}
			return nil
		})
		return result, err
	}
	if (scope.index != nil && n.FilePath == "") || !v.visible(n.FilePath, rank) {
		return nil, nil
	}
	return n, nil
}
