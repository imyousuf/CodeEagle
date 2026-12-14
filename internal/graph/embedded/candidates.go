package embedded

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	search "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

const presencePrefix = "lookup-presence\x00"
const countPrefix = "lookup-cardinality\x00"

func backfillCardinality(db *badger.DB) error {
	counts := map[string]uint64{}
	wb := db.NewWriteBatch()
	defer wb.Cancel()
	err := db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()
		prefix := []byte(presencePrefix)
		last := ""
		var scopes []string
		flush := func() error {
			if len(scopes) > 0 {
				key, _ := json.Marshal(scopes)
				counts[string(key)]++
				return wb.Set(fileIndexKey(presencePrefix, last), key)
			}
			return nil
		}
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			id, scope, _ := strings.Cut(strings.TrimSuffix(string(it.Item().Key()[len(prefix):]), "\x00"), "\x00")
			if scope == "" {
				continue
			} // Per-ID membership summary, not a scope row.
			if id != last {
				if err := flush(); err != nil {
					return err
				}
				scopes = nil
				last = id
			}
			scopes = append(scopes, scope)
		}
		return flush()
	})
	if err != nil {
		return err
	}
	for group, n := range counts {
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], n)
		if err := wb.Set([]byte(countPrefix+group), buf[:]); err != nil {
			return err
		}
	}
	return wb.Flush()
}

func updateLookupCount(txn *badger.Txn, scope, id string, present bool) error {
	// Opening an iterator here sorts all pending writes for every inserted
	// node. A per-ID membership row keeps large transactions linear in size.
	membershipKey := fileIndexKey(presencePrefix, id)
	var before []string
	item, err := txn.Get(membershipKey)
	if err == nil {
		err = item.Value(func(v []byte) error { return json.Unmarshal(v, &before) })
	}
	if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	var after []string
	for _, s := range before {
		if s != scope {
			after = append(after, s)
		}
	}
	if present {
		after = append(after, scope)
	}
	sort.Strings(after)
	change := func(scopes []string, delta int64) error {
		if len(scopes) == 0 {
			return nil
		}
		data, _ := json.Marshal(scopes)
		key := append([]byte(countPrefix), data...)
		var n uint64
		item, err := txn.Get(key)
		if err == nil {
			err = item.Value(func(v []byte) error { n = binary.BigEndian.Uint64(v); return nil })
		}
		if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
		n = uint64(int64(n) + delta)
		if n == 0 {
			return txn.Delete(key)
		}
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], n)
		return txn.Set(key, buf[:])
	}
	if err := change(before, -1); err != nil {
		return err
	}
	if err := change(after, 1); err != nil {
		return err
	}
	if len(after) == 0 {
		if err := txn.Delete(membershipKey); err != nil {
			return err
		}
	} else {
		data, _ := json.Marshal(after)
		if err := txn.Set(membershipKey, data); err != nil {
			return err
		}
	}
	key := fileIndexKey(presencePrefix, id, scope)
	if present {
		return txn.Set(key, nil)
	}
	return txn.Delete(key)
}

func scopeCardinality(txn *badger.Txn, scopes map[string]bool, union bool) (int, error) {
	total := 0
	opts := badger.DefaultIteratorOptions
	it := txn.NewIterator(opts)
	defer it.Close()
	prefix := []byte(countPrefix)
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		var group []string
		if err := json.Unmarshal(it.Item().Key()[len(prefix):], &group); err != nil {
			return 0, err
		}
		multiple := 0
		for _, scope := range group {
			if scopes[scope] {
				multiple++
			}
		}
		if union && multiple > 1 {
			multiple = 1
		}
		if multiple > 0 {
			if err := it.Item().Value(func(v []byte) error { total += multiple * int(binary.BigEndian.Uint64(v)); return nil }); err != nil {
				return 0, err
			}
		}
	}
	return total, nil
}

// KeywordCandidates reads only matching postings. Cardinality counters retain
// the scan oracle's IDF denominator; candidate count must never replace it.
func (s *BranchStore) KeywordCandidates(ctx context.Context, terms []string) (*search.Candidates, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	ready, e := s.indexReady(ctx, lookupSchemaKey)
	if e != nil {
		return nil, e
	}
	if !ready {
		return search.ScanCandidates(ctx, s, terms)
	}
	c := &search.Candidates{Packages: make([][]*graph.Node, len(terms))}
	seen := map[string]bool{}
	for j, term := range terms {
		c.Packages[j], _ = s.QueryNodes(ctx, graph.NodeFilter{Package: term})
		var match func(string) bool
		if len(term) >= 4 {
			match = func(word string) bool { return strings.HasPrefix(word, term) }
		}
		ns, err := s.lookupNodes(ctx, "word", term, match)
		if err != nil {
			return nil, err
		}
		for _, n := range ns {
			if !seen[n.ID] && search.TermCredit(term, search.Tokenize(n.Name)) > 0 {
				seen[n.ID] = true
				c.Names = append(c.Names, n)
			}
		}
	}
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, err
	}
	err = s.read(ctx, func(txn *badger.Txn) error {
		physical := map[string]bool{}
		if v == nil {
			for _, scope := range s.readBranches {
				physical[scope] = true
			}
		} else {
			for _, scope := range v.scopes {
				if scope.index == nil {
					physical[scope.name] = true
				}
			}
		}
		n, err := scopeCardinality(txn, physical, v != nil)
		if err != nil {
			return err
		}
		c.Scanned = n
		if v == nil {
			// With one physical scope there is no lower-scope shadow to
			// reconcile. The indexed lookup already decoded the winning nodes.
			if len(s.readBranches) == 1 {
				return nil
			}
			c.Scanned = 0
			for _, scope := range s.readBranches {
				count, err := scopeCardinality(txn, map[string]bool{scope: true}, false)
				if err != nil {
					return err
				}
				c.Scanned += count
			}
			// Legacy physical reads count nonmatching duplicate IDs repeatedly, but
			// skip an ID in later scopes once its name matched an earlier scope.
			for i, candidate := range c.Names {
				matched := false
				for _, scope := range s.readBranches {
					observeLookup(ctx, scope)
					node, err := getNodeInTxn(txn, scope, candidate.ID)
					if errors.Is(err, badger.ErrKeyNotFound) {
						continue
					}
					if err != nil {
						return err
					}
					if matched {
						c.Scanned--
						continue
					}
					for _, term := range terms {
						if search.TermCredit(term, search.Tokenize(node.Name)) > 0 {
							// Query order must not select a lower-scope name when
							// another term matches the higher-scope version.
							tagNodeSource(node, scope)
							c.Names[i] = node
							matched = true
							break
						}
					}
				}
			}
			return nil
		}
		baseCount := c.Scanned
		delta, err := v.cardinalityDelta(ctx, func() (int, error) {
			err := func() error {
				affected := map[string]bool{}
				overlay := map[string]bool{}
				for rank, scope := range v.scopes {
					if scope.index == nil {
						continue
					}
					for _, node := range scope.index.Nodes() {
						affected[node.ID] = true
						node, err = v.visibleNode(ctx, node, rank)
						if err != nil {
							return err
						}
						if node != nil {
							overlay[node.ID] = true
						}
					}
				}
				for path := range v.owners {
					for scope := range physical {
						ids, err := lookupIDs(txn, scope, "file", path, nil)
						if err != nil {
							return err
						}
						for _, id := range ids {
							affected[id] = true
						}
						// Shared structural nodes can survive a masked canonical source file.
						prefix := sharedKey("sf", scope, path)
						opts := badger.DefaultIteratorOptions
						opts.PrefetchValues = false
						it := txn.NewIterator(opts)
						for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
							affected[strings.TrimSuffix(string(it.Item().Key()[len(prefix):]), "\x00")] = true
						}
						it.Close()
					}
				}
				for id := range affected {
					existed, visible := false, false
					for rank, scope := range v.scopes {
						if scope.index != nil {
							continue
						}
						observeLookup(ctx, scope.name)
						node, err := getNodeInTxn(txn, scope.name, id)
						if errors.Is(err, badger.ErrKeyNotFound) {
							continue
						}
						if err != nil {
							return err
						}
						existed = true
						node, err = v.visibleNode(ctx, node, rank)
						if err != nil {
							return err
						}
						visible = visible || node != nil
					}
					if existed {
						c.Scanned--
					}
					if visible || overlay[id] {
						c.Scanned++
					}
				}
				return nil
			}()
			return c.Scanned - baseCount, err
		})
		c.Scanned = baseCount + delta
		return err
	})
	return c, err
}
