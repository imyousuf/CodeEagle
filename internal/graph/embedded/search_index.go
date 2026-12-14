package embedded

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

const searchPrefix = "lookup-search-v2\x00"
const searchSchemaKey = "lookup-search-schema\x00v2"

var ErrSearchIndexUnavailable = errors.New("search index upgrade is not complete")

func searchKey(parts ...string) []byte { return fileIndexKey(searchPrefix, parts...) }
func searchNumber(txn *badger.Txn, key []byte) (uint64, error) {
	item, err := txn.Get(key)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n uint64
	err = item.Value(func(v []byte) error {
		if len(v) != 8 {
			return fmt.Errorf("invalid search ordinal")
		}
		n = binary.BigEndian.Uint64(v)
		return nil
	})
	return n, err
}
func searchOrdinal(txn *badger.Txn, scope, id string) (uint64, error) {
	key := searchKey("id", scope, id)
	n, err := searchNumber(txn, key)
	if err != nil || n != 0 {
		return n, err
	}
	seq := searchKey("sequence", scope)
	n, err = searchNumber(txn, seq)
	if err != nil {
		return 0, err
	}
	n++
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], n)
	if err := txn.Set(seq, buf[:]); err != nil {
		return 0, err
	}
	if err := txn.Set(key, buf[:]); err != nil {
		return 0, err
	}
	if err := updateSearchOrder(txn, scope, id, n, false); err != nil {
		return 0, err
	}
	return n, txn.Set(searchKey("ordinal", scope, fmt.Sprintf("%016x", n)), []byte(id))
}

func updateSearchNode(txn *badger.Txn, scope string, old, next *graph.Node) error {
	id := old.ID
	if next != nil {
		id = next.ID
	}
	if id == "" {
		return nil
	}
	n, err := searchOrdinal(txn, scope, id)
	if err != nil {
		return err
	}
	before := map[string][]string{}
	after := map[string][]string{}
	if old.ID != "" {
		before = layers.SearchLookupValues(old)
	}
	if next != nil {
		after = layers.SearchLookupValues(next)
	}
	changes := map[string]int{}
	for kind, values := range before {
		for _, value := range values {
			changes[kind+"\x00"+value]--
		}
	}
	for kind, values := range after {
		for _, value := range values {
			changes[kind+"\x00"+value]++
		}
	}
	for term, delta := range changes {
		if delta == 0 {
			continue
		}
		kind, value, _ := strings.Cut(term, "\x00")
		key := searchKey("posting", scope, kind, value, fmt.Sprintf("%016x", n/searchBlockSize))
		var block searchBitmap
		item, err := txn.Get(key)
		if err == nil {
			err = item.Value(func(v []byte) error { var e error; block, e = decodeSearchBitmap(v); return e })
		}
		if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
		bit := int(n % searchBlockSize)
		if delta > 0 {
			block.set(bit)
		} else {
			block[bit/64] &^= uint64(1) << uint(bit%64)
		}
		if block.count() == 0 {
			err = txn.Delete(key)
		} else {
			err = txn.Set(key, block.encode())
		}
		if err != nil {
			return err
		}
	}
	for _, valid := range []bool{false, true} {
		kind := "degree-bit"
		if valid {
			kind = "valid-degree-bit"
		}
		degree, err := storedDegreeKind(txn, scope, id, valid)
		if err != nil {
			return err
		}
		if next == nil {
			if err := updateSearchDegreeKind(txn, scope, n, degree, 0, kind); err != nil {
				return err
			}
		}
		if old.ID == "" && next != nil {
			if err := updateSearchDegreeKind(txn, scope, n, 0, degree, kind); err != nil {
				return err
			}
		}
	}
	if next == nil {
		if err := updateSearchDegreeKind(txn, scope, n, 1, 0, "canonical-package"); err != nil {
			return err
		}
		if err := updateSearchOrder(txn, scope, id, n, true); err != nil {
			return err
		}
		if err := txn.Delete(searchKey("id", scope, id)); err != nil {
			return err
		}
		if err := txn.Delete(searchKey("ordinal", scope, fmt.Sprintf("%016x", n))); err != nil {
			return err
		}
		count, err := scopeCardinality(txn, map[string]bool{scope: true}, false)
		if err != nil {
			return err
		}
		if count <= 1 {
			return txn.Delete(searchKey("sequence", scope))
		}
	}
	return nil
}

func searchBlocks(txn *badger.Txn, scope string, probes []layers.SearchProbe) (map[uint64]searchBitmap, error) {
	out := map[uint64]searchBitmap{}
	for _, probe := range probes {
		probe.Value = layers.SearchBucket(probe.Value)
		base := searchKey("posting", scope, probe.Kind)
		prefix := searchKey("posting", scope, probe.Kind, probe.Value)
		if probe.Prefix {
			prefix = append(append([]byte(nil), base...), probe.Value...)
		}
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			rest := string(it.Item().Key()[len(base):])
			_, tail, ok := strings.Cut(rest, "\x00")
			if !ok {
				it.Close()
				return nil, fmt.Errorf("invalid search posting key")
			}
			var number uint64
			if _, err := fmt.Sscanf(strings.TrimSuffix(tail, "\x00"), "%x", &number); err != nil {
				it.Close()
				return nil, err
			}
			var block searchBitmap
			err := it.Item().Value(func(v []byte) error { var e error; block, e = decodeSearchBitmap(v); return e })
			if err != nil {
				it.Close()
				return nil, err
			}
			out[number] = out[number].or(block)
		}
		it.Close()
	}
	return out, nil
}

// WhereCandidates preserves scope/ID order while acquiring only text or
// identifier matches. Bitmap reads never walk individual posting rows.
func (s *BranchStore) WhereCandidates(ctx context.Context, probes []layers.SearchProbe) ([]*graph.Node, int, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	ready, e := s.SearchIndexReady(ctx)
	if e != nil {
		return nil, 0, e
	}
	if !ready {
		return nil, 0, ErrSearchIndexUnavailable
	}
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, 0, err
	}
	var scopes []readScope
	if v != nil {
		scopes = v.scopes
	} else {
		for _, name := range s.readBranches {
			scopes = append(scopes, readScope{name: name})
		}
	}
	seen := map[string]bool{}
	var out []*graph.Node
	physical := map[string]bool{}
	total := 0
	err = s.read(ctx, func(txn *badger.Txn) error {
		for rank, scope := range scopes {
			var candidates []*graph.Node
			if scope.index != nil {
				for _, p := range probes {
					var match func(string) bool
					if p.Prefix {
						match = func(word string) bool { return strings.HasPrefix(word, p.Value) }
					}
					candidates = append(candidates, scope.index.Lookup(p.Kind, p.Value, match)...)
				}
			} else {
				physical[scope.name] = true
				blocks, err := searchBlocks(txn, scope.name, probes)
				if err != nil {
					return err
				}
				var ids []string
				for number, block := range blocks {
					var readErr error
					block.each(func(bit int) bool {
						item, e := txn.Get(searchKey("ordinal", scope.name, fmt.Sprintf("%016x", number*searchBlockSize+uint64(bit))))
						if e != nil {
							readErr = e
							return false
						}
						e = item.Value(func(data []byte) error { ids = append(ids, string(data)); return nil })
						readErr = e
						return e == nil
					})
					if readErr != nil {
						return readErr
					}
				}
				// Shared contributors can carry text absent from the canonical
				// physical row. Resolve their current visible contribution below.
				unique := map[string]bool{}
				for _, id := range ids {
					unique[id] = true
				}
				for _, p := range probes {
					value := layers.SearchBucket(p.Value)
					var match func(string) bool
					if p.Prefix {
						match = func(word string) bool { return strings.HasPrefix(word, value) }
					}
					shared, e := lookupIDs(txn, scope.name, p.Kind, value, match)
					if e != nil {
						return e
					}
					for _, id := range shared {
						if !unique[id] {
							unique[id] = true
							ids = append(ids, id)
						}
					}
				}
				sort.Strings(ids)
				for _, id := range ids {
					observeLookup(ctx, scope.name)
					n, e := getNodeInTxn(txn, scope.name, id)
					if errors.Is(e, badger.ErrKeyNotFound) {
						continue
					}
					if e != nil {
						return e
					}
					candidates = append(candidates, n)
				}
			}
			sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })
			for _, n := range candidates {
				if err := ctx.Err(); err != nil {
					return err
				}
				if seen[n.ID] {
					continue
				}
				if v != nil {
					n, err = v.visibleNode(ctx, n, rank)
					if err != nil {
						return err
					}
					if n == nil {
						continue
					}
					v.tag(n, scope.name)
				} else {
					// A lower-scope match must not resurrect a shadowed node.
					for _, higher := range s.readBranches[:rank] {
						if _, e := txn.Get(nodeKey(higher, n.ID)); e == nil {
							n = nil
							break
						} else if !errors.Is(e, badger.ErrKeyNotFound) {
							return e
						}
					}
					if n == nil {
						continue
					}
					tagNodeSource(n, scope.name)
				}
				seen[n.ID] = true
				out = append(out, n)
			}
		}
		var e error
		total, e = scopeCardinality(txn, physical, true)
		return e
	})
	if err != nil {
		return nil, 0, err
	}
	if v != nil {
		counts, e := s.KeywordCandidates(ctx, nil)
		if e != nil {
			return nil, 0, e
		}
		total = counts.Scanned
	}
	return out, total, nil
}

// backfillSearch is the explicit writer-side upgrade; readers never invoke it.
func backfillSearch(db *badger.DB) error {
	return backfillSearchContext(context.Background(), db, nil)
}
