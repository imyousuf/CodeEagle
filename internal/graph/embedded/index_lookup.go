package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

const lookupPrefix = "idx:lookup\x00"
const lookupSchemaKey = "lookup-schema\x00v2"

func lookupNodeKeys(scope string, n *graph.Node) [][]byte {
	var out [][]byte
	for kind, values := range layers.LookupValues(n) {
		for _, value := range values {
			out = append(out, fileIndexKey(lookupPrefix, scope, kind, value, n.ID))
		}
	}
	return out
}

// indexNodeMutation updates auxiliary rows in the node's own transaction.
func indexNodeMutation(txn *badger.Txn, key, value []byte, remove bool) error {
	if !strings.HasPrefix(string(key), prefixNode) {
		return nil
	}
	var old graph.Node
	item, err := txn.Get(key)
	if err == nil {
		err = item.Value(func(v []byte) error { return json.Unmarshal(v, &old) })
	}
	if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	var next graph.Node
	if !remove {
		if err := json.Unmarshal(value, &next); err != nil {
			return err
		}
	}
	id := next.ID
	if remove {
		id = old.ID
	}
	if id == "" {
		return nil
	}
	scope := strings.TrimSuffix(strings.TrimPrefix(string(key), prefixNode), ":"+id)
	if (old.ID != "") != !remove {
		if err := changeEndpointPresence(txn, scope, id, !remove); err != nil {
			return err
		}
	}
	var searchNext *graph.Node
	if !remove {
		searchNext = &next
	}
	if err := updateSearchNode(txn, scope, &old, searchNext); err != nil {
		return err
	}
	if old.ID != "" {
		for _, k := range lookupNodeKeys(scope, &old) {
			if err := txn.Delete(k); err != nil {
				return err
			}
		}
	}
	if !remove {
		for _, k := range lookupNodeKeys(scope, &next) {
			if err := txn.Set(k, nil); err != nil {
				return err
			}
		}
	}
	if err := updateCanonicalPackages(txn, scope, &old, searchNext); err != nil {
		return err
	}
	if (old.ID != "") != !remove {
		return updateLookupCount(txn, scope, id, !remove)
	}
	return nil
}

func lookupIDs(txn *badger.Txn, scope, kind, value string, match func(string) bool) ([]string, error) {
	prefix := fileIndexKey(lookupPrefix, scope, kind)
	if match == nil {
		prefix = fileIndexKey(lookupPrefix, scope, kind, value)
	}
	base := prefix
	if match != nil && (kind == "word" || kind == "where-word") {
		prefix = append(append([]byte(nil), prefix...), []byte(value)...)
	} else if match != nil && kind == "name" {
		if end := strings.IndexAny(value, "*?[\\"); end > 0 {
			prefix = append(append([]byte(nil), prefix...), []byte(value[:end])...)
		}
	}
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false
	it := txn.NewIterator(opts)
	defer it.Close()
	ids := map[string]bool{}
	for it.Seek(prefix); it.ValidForPrefix(prefix); {
		key := string(it.Item().Key())
		rest := strings.TrimSuffix(key[len(base):], "\x00")
		if match == nil {
			id, _, _ := strings.Cut(rest, "\x00")
			ids[id] = true
			it.Next()
			continue
		}
		word, id, ok := strings.Cut(rest, "\x00")
		id, _, _ = strings.Cut(id, "\x00")
		if !ok {
			it.Next()
			continue
		}
		if match(word) {
			ids[id] = true
			it.Next()
		} else {
			it.Seek(append(fileIndexKey(lookupPrefix, scope, kind, word), 0xff))
		}
	}
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func (s *BranchStore) lookupNodes(ctx context.Context, kind, value string, match func(string) bool, filters ...func(*graph.Node) bool) ([]*graph.Node, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	ready, e := s.indexReady(ctx, lookupSchemaKey)
	if e != nil {
		return nil, e
	}
	if !ready {
		nodes, e := s.QueryNodes(ctx, graph.NodeFilter{})
		if e != nil {
			return nil, e
		}
		var out []*graph.Node
		for _, n := range nodes {
			matched := false
			for _, v := range layers.LookupValues(n)[kind] {
				if match == nil && v == value || match != nil && match(v) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			valid := true
			for _, filter := range filters {
				if !filter(n) {
					valid = false
					break
				}
			}
			if valid {
				out = append(out, n)
			}
		}
		return out, nil
	}
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, err
	}
	scopes := []readScope{}
	if v != nil {
		scopes = v.scopes
	} else {
		for _, name := range s.readBranches {
			scopes = append(scopes, readScope{name: name})
		}
	}
	seen := map[string]bool{}
	var out []*graph.Node
	err = s.read(ctx, func(txn *badger.Txn) error {
		for rank, scope := range scopes {
			var nodes []*graph.Node
			if scope.index != nil {
				nodes = scope.index.Lookup(kind, value, match)
			} else {
				ids, err := lookupIDs(txn, scope.name, kind, value, match)
				if err != nil {
					return err
				}
				for _, id := range ids {
					observeLookup(ctx, scope.name)
					n, err := getNodeInTxn(txn, scope.name, id)
					if errors.Is(err, badger.ErrKeyNotFound) {
						continue
					}
					if err != nil {
						return err
					}
					nodes = append(nodes, n)
				}
			}
			for _, n := range nodes {
				if err := ctx.Err(); err != nil {
					return err
				}
				if seen[n.ID] {
					continue
				}
				if v != nil {
					var err error
					n, err = v.visibleNode(ctx, n, rank)
					if err != nil {
						return err
					}
					if n == nil {
						continue
					}
					n, err = v.node(ctx, n.ID)
					if err != nil {
						return err
					}
					if n == nil {
						continue
					}
					matches := false
					for _, candidate := range layers.LookupValues(n)[kind] {
						if (match == nil && candidate == value) || (match != nil && match(candidate)) {
							matches = true
							break
						}
					}
					if !matches {
						continue
					}
				} else {
					tagNodeSource(n, scope.name)
				}
				valid := true
				for _, filter := range filters {
					if !filter(n) {
						valid = false
						break
					}
				}
				if !valid {
					continue
				}
				seen[n.ID] = true
				out = append(out, n)
			}
		}
		return nil
	})
	return out, err
}

// NodesNamed includes simple and qualified names; IDs remain point lookups.
func (s *BranchStore) NodesNamed(ctx context.Context, name string) ([]*graph.Node, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	var out []*graph.Node
	seen := map[string]bool{}
	for _, kind := range []string{"name", "qualified"} {
		ns, err := s.lookupNodes(ctx, kind, name, nil)
		if err != nil {
			return nil, err
		}
		for _, n := range ns {
			visible, err := s.GetNode(ctx, n.ID)
			if err != nil {
				return nil, err
			}
			n = visible
			if n.Name != name && n.QualifiedName != name {
				continue
			}
			if !seen[n.ID] {
				seen[n.ID] = true
				out = append(out, n)
			}
		}
	}
	return out, nil
}

// NodesUnder selects a directory's immediate files or its recursive subtree.
func (s *BranchStore) NodesUnder(ctx context.Context, path string, recursive bool) ([]*graph.Node, error) {
	kind := "directory"
	if recursive {
		kind = "under"
	}
	path = filepath.ToSlash(filepath.Clean(path))
	return s.visibleLookup(ctx, kind, path)
}

func (s *BranchStore) DirectoryNames(ctx context.Context, name string) ([]*graph.Node, error) {
	return s.visibleLookup(ctx, "directory-name", name)
}

// Candidate indexes can include lower-scope versions and shared contributors.
// Match the winning node, as a whole-view scan followed by filtering would.
func (s *BranchStore) visibleLookup(ctx context.Context, kind, value string) ([]*graph.Node, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	nodes, err := s.lookupNodes(ctx, kind, value, nil)
	if err != nil {
		return nil, err
	}
	var out []*graph.Node
	for _, candidate := range nodes {
		n, err := s.GetNode(ctx, candidate.ID)
		if err != nil {
			return nil, err
		}
		for _, actual := range layers.LookupValues(n)[kind] {
			if actual == value {
				out = append(out, n)
				break
			}
		}
	}
	return out, nil
}

// backfillLookups runs once on writable open. Partial backfills are idempotent;
// the version marker is installed only after every bounded write has flushed.
func backfillLookups(db *badger.DB) error {
	if err := backfillDegrees(db); err != nil {
		return err
	}
	marker := []byte(lookupSchemaKey)
	err := db.View(func(txn *badger.Txn) error { _, err := txn.Get(marker); return err })
	if err == nil {
		return nil
	}
	if !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	wb := db.NewWriteBatch()
	defer wb.Cancel()
	err = db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		it := txn.NewIterator(opts)
		defer it.Close()
		prefix := []byte(prefixNode)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			var n graph.Node
			if err := it.Item().Value(func(v []byte) error { return json.Unmarshal(v, &n) }); err != nil {
				return err
			}
			scope := strings.TrimSuffix(strings.TrimPrefix(string(it.Item().Key()), prefixNode), ":"+n.ID)
			for _, key := range lookupNodeKeys(scope, &n) {
				if err := wb.Set(key, nil); err != nil {
					return err
				}
			}
			if err := wb.Set(fileIndexKey(presencePrefix, n.ID, scope), nil); err != nil {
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
	if err := backfillCardinality(db); err != nil {
		return err
	}
	if err := backfillSharedLookups(db); err != nil {
		return err
	}
	return db.Update(func(txn *badger.Txn) error { return txn.Set(marker, []byte{1}) })
}
