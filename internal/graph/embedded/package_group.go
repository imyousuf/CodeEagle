package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

const packageGroupSchemaKey = "lookup-package-group-schema\x00v1"

func (s *BranchStore) PackageGroupsReady(ctx context.Context) (bool, error) {
	return s.indexReady(ctx, packageGroupSchemaKey)
}

func packageGroupValue(directory, name string) string {
	return layers.PackageGroupValue(directory, name)
}

func (s *BranchStore) PackageGroup(ctx context.Context, directory, name string) ([]*graph.Node, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	ready, err := s.indexReady(ctx, packageGroupSchemaKey)
	if err != nil {
		return nil, err
	}
	value := packageGroupValue(directory, name)
	if ready {
		v, err := s.layerView(ctx)
		if err != nil {
			return nil, err
		}
		if v != nil {
			return s.visibleLookup(ctx, "package-group", value)
		}
		candidates, err := s.lookupNodes(ctx, "package-group", value, nil)
		if err != nil {
			return nil, err
		}
		var out []*graph.Node
		err = s.read(ctx, func(txn *badger.Txn) error {
			for _, candidate := range candidates {
				// Match the existing Type=Package query: physical scopes select
				// the first package version before grouping by directory/name.
				for _, scope := range s.readBranches {
					observeLookup(ctx, scope)
					n, err := getNodeInTxn(txn, scope, candidate.ID)
					if errors.Is(err, badger.ErrKeyNotFound) {
						continue
					}
					if err != nil {
						return err
					}
					if n.Type != graph.NodePackage {
						continue
					}
					if packageGroupValue(filepath.Dir(n.FilePath), n.Name) == value {
						tagNodeSource(n, scope)
						out = append(out, n)
					}
					break
				}
			}
			return nil
		})
		return out, err
	}
	// Read-only legacy indexes never backfill on a request.
	nodes, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodePackage})
	if err != nil {
		return nil, err
	}
	var out []*graph.Node
	for _, n := range nodes {
		if packageGroupValue(filepath.Dir(n.FilePath), n.Name) == value {
			out = append(out, n)
		}
	}
	return out, nil
}

// Package type indexes bound this upgrade to package rows, not all code nodes.
// Existing physical and contributor mutations maintain the new lookup kind.
func backfillPackageGroups(db *badger.DB) error {
	err := db.View(func(txn *badger.Txn) error { _, err := txn.Get([]byte(packageGroupSchemaKey)); return err })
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
		scopes := map[string]bool{}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		counts := txn.NewIterator(opts)
		for counts.Seek([]byte(countPrefix)); counts.ValidForPrefix([]byte(countPrefix)); counts.Next() {
			var group []string
			if err := json.Unmarshal(counts.Item().Key()[len(countPrefix):], &group); err != nil {
				counts.Close()
				return err
			}
			for _, scope := range group {
				scopes[scope] = true
			}
		}
		counts.Close()
		for scope := range scopes {
			it := txn.NewIterator(opts)
			sources := txn.NewIterator(opts)
			write := func(n *graph.Node, owner string) error {
				if n.Type != graph.NodePackage {
					return nil
				}
				k := fileIndexKey(lookupPrefix, scope, "package-group", packageGroupValue(filepath.Dir(n.FilePath), n.Name), n.ID)
				if owner != "" {
					k = append(k, []byte(owner+"\x00")...)
				}
				return wb.Set(k, nil)
			}
			scan := func() error {
				prefix := indexTypeKey(scope, graph.NodePackage, "")
				for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
					id := string(it.Item().Key()[len(prefix):])
					n, err := getNodeInTxn(txn, scope, id)
					if errors.Is(err, badger.ErrKeyNotFound) {
						continue
					}
					if err != nil {
						return err
					}
					if err := write(n, ""); err != nil {
						return err
					}
					sourcePrefix := sharedKey("sn", scope, id)
					for sources.Seek(sourcePrefix); sources.ValidForPrefix(sourcePrefix); sources.Next() {
						var source graph.Node
						if err := sources.Item().Value(func(data []byte) error { return json.Unmarshal(data, &source) }); err != nil {
							return err
						}
						owner := strings.TrimSuffix(string(sources.Item().Key()[len(sourcePrefix):]), "\x00")
						if err := write(&source, owner); err != nil {
							return err
						}
					}
				}
				return nil
			}
			err := scan()
			sources.Close()
			it.Close()
			if err != nil {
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
	return db.Update(func(txn *badger.Txn) error { return txn.Set([]byte(packageGroupSchemaKey), []byte{1}) })
}
