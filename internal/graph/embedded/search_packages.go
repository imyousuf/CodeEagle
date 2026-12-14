package embedded

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Mirrors the canonical package policy: referenced summary owners, then
// standalone cards, then path and ID. Only one indexed directory/name group
// is read when a package changes; requests consume the resulting bitmap.
func canonicalPackage(nodes []*graph.Node) *graph.Node {
	refs := map[string]bool{}
	for _, n := range nodes {
		if id := n.Properties["summary_owner"]; id != "" {
			refs[id] = true
		}
	}
	rank := func(n *graph.Node) int {
		if refs[n.ID] || n.Properties["summary_owner"] == n.ID {
			return 2
		}
		if n.Properties["summary_owner"] == "" && (n.Properties["summary_text"] != "" || n.Properties["package_card"] != "") {
			return 1
		}
		return 0
	}
	var owner *graph.Node
	for _, n := range nodes {
		if owner == nil || rank(n) > rank(owner) || rank(n) == rank(owner) && (n.FilePath < owner.FilePath || n.FilePath == owner.FilePath && n.ID < owner.ID) {
			owner = n
		}
	}
	return owner
}

func packageGroupNodes(txn *badger.Txn, scope, group string, old, next *graph.Node) ([]*graph.Node, error) {
	ids, err := lookupIDs(txn, scope, "package-group", group, nil)
	if err != nil {
		return nil, err
	}
	var nodes []*graph.Node
	for _, id := range ids {
		var n *graph.Node
		if old != nil && old.ID == id {
			n = next
		} else if next != nil && next.ID == id {
			n = next
		} else {
			n, err = getNodeInTxn(txn, scope, id)
			if errors.Is(err, badger.ErrKeyNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
		}
		if n != nil && n.Type == graph.NodePackage && packageGroupValue(filepath.Dir(n.FilePath), n.Name) == group {
			nodes = append(nodes, n)
		}
	}
	return nodes, nil
}

func updateCanonicalPackages(txn *badger.Txn, scope string, old, next *graph.Node) error {
	groups := map[string]bool{}
	for _, n := range []*graph.Node{old, next} {
		if n != nil && n.ID != "" && n.Type == graph.NodePackage {
			groups[packageGroupValue(filepath.Dir(n.FilePath), n.Name)] = true
		}
	}
	for group := range groups {
		key := searchKey("package-owner", scope, group)
		item, err := txn.Get(key)
		previous := ""
		if err == nil {
			err = item.Value(func(v []byte) error { previous = string(v); return nil })
		}
		if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
		nodes, err := packageGroupNodes(txn, scope, group, old, next)
		if err != nil {
			return err
		}
		owner := canonicalPackage(nodes)
		winner := ""
		if owner != nil {
			winner = owner.ID
		}
		if previous == winner {
			continue
		}
		if previous != "" {
			ordinal, err := searchNumber(txn, searchKey("id", scope, previous))
			if err != nil {
				return err
			}
			if ordinal != 0 {
				if err := updateSearchDegreeKind(txn, scope, ordinal, 1, 0, "canonical-package"); err != nil {
					return err
				}
			}
		}
		if winner == "" {
			if err := txn.Delete(key); err != nil {
				return err
			}
			continue
		}
		ordinal, err := searchNumber(txn, searchKey("id", scope, winner))
		if err != nil {
			return err
		}
		if ordinal != 0 {
			if err := updateSearchDegreeKind(txn, scope, ordinal, 0, 1, "canonical-package"); err != nil {
				return err
			}
		}
		if err := txn.Set(key, []byte(winner)); err != nil {
			return err
		}
	}
	return nil
}

// Backfill walks package-group keys, not the node scope. Owner containers are
// aggregated separately and written once; only one group's payloads are live.
func backfillSearchPackages(ctx context.Context, db *badger.DB) error {
	defer upgradeTiming("package-owners")()
	wb := db.NewWriteBatch()
	wb.SetMaxPendingTxns(1)
	defer wb.Cancel()
	blocks := map[string]searchBitmap{}
	err := db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		scopes := txn.NewIterator(opts)
		defer scopes.Close()
		prefix := searchKey("sequence")
		for scopes.Seek(prefix); scopes.ValidForPrefix(prefix); scopes.Next() {
			scope := strings.TrimSuffix(string(scopes.Item().Key()[len(prefix):]), "\x00")
			it := txn.NewIterator(opts)
			base := fileIndexKey(lookupPrefix, scope, "package-group")
			err := func() error {
				for it.Seek(base); it.ValidForPrefix(base); {
					if err := ctx.Err(); err != nil {
						return err
					}
					group, _, ok := strings.Cut(string(it.Item().Key()[len(base):]), "\x00")
					if !ok {
						break
					}
					nodes, err := packageGroupNodes(txn, scope, group, nil, nil)
					if err != nil {
						return err
					}
					if owner := canonicalPackage(nodes); owner != nil {
						ordinal, err := searchNumber(txn, searchKey("id", scope, owner.ID))
						if err != nil {
							return err
						}
						if ordinal != 0 {
							key := string(searchKey("posting", scope, "canonical-package", "0", fmt.Sprintf("%016x", ordinal/searchBlockSize)))
							b := blocks[key]
							b.set(int(ordinal % searchBlockSize))
							blocks[key] = b
						}
						if err := wb.Set(searchKey("package-owner", scope, group), []byte(owner.ID)); err != nil {
							return err
						}
					}
					it.Seek(append(fileIndexKey(lookupPrefix, scope, "package-group"), []byte(group+"\x01")...))
				}
				return nil
			}()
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
	for key, b := range blocks {
		if err := wb.Set([]byte(key), b.encode()); err != nil {
			return err
		}
	}
	return wb.Flush()
}
