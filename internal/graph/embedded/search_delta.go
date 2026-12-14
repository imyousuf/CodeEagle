package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

type aggregateBuildKey struct{}

// WithAggregateBuildObserver distinguishes cold diff construction from warm
// result reads. The observer is called once for each cached build.
func WithAggregateBuildObserver(ctx context.Context, fn func(string)) context.Context {
	return context.WithValue(ctx, aggregateBuildKey{}, fn)
}

// Delta columns contain changed files, their shared contributors and affected
// edge endpoints. They never contain a copy of the main graph.
type aggregateDelta struct {
	excluded         SearchSet
	ordinals         map[string]uint64
	ids              map[uint64]string
	nodes            map[string]*graph.Node
	columns          map[string]map[string]SearchSet
	terms            map[string][]string
	variants         []aggregateScope
	masks            map[string]SearchSet
	lexical, visible []string
}

func newAggregateDelta() *aggregateDelta {
	return &aggregateDelta{excluded: SearchSet{}, ordinals: map[string]uint64{}, ids: map[uint64]string{}, nodes: map[string]*graph.Node{}, columns: map[string]map[string]SearchSet{}, masks: map[string]SearchSet{}}
}
func (d *aggregateDelta) add(kind, value string, ordinal uint64) {
	if d.columns[kind] == nil {
		d.columns[kind] = map[string]SearchSet{}
	}
	if d.columns[kind][value] == nil {
		d.columns[kind][value] = SearchSet{}
	}
	d.columns[kind][value].Add(ordinal)
}
func (d *aggregateDelta) column(kind, value string, prefix bool) SearchSet {
	if !prefix {
		return d.columns[kind][value]
	}
	out := SearchSet{}
	terms := d.terms[kind]
	for i := sort.SearchStrings(terms, value); i < len(terms) && strings.HasPrefix(terms[i], value); i++ {
		out = out.Or(d.columns[kind][terms[i]])
	}
	return out
}
func (v *maskedView) searchDelta(ctx context.Context, txn *badger.Txn, main string) (*aggregateDelta, error) {
	var key strings.Builder
	for _, scope := range v.scopes {
		generation, err := readGeneration(txn, scope.name)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&key, "%s\x00%d\x00", scope.name, generation)
	}
	v.aggregateMu.Lock()
	defer v.aggregateMu.Unlock()
	if d := v.aggregates[key.String()]; d != nil {
		return d, nil
	}
	d, err := v.buildSearchDelta(ctx, txn, main)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if v.aggregates == nil {
		v.aggregates = map[string]*aggregateDelta{}
	}
	if len(v.aggregates) >= 2 {
		for old := range v.aggregates {
			delete(v.aggregates, old)
			break
		}
	}
	v.aggregates[key.String()] = d
	return d, nil
}
func (v *maskedView) buildSearchDelta(ctx context.Context, txn *badger.Txn, main string) (*aggregateDelta, error) {
	if observe, ok := ctx.Value(aggregateBuildKey{}).(func(string)); ok {
		observe(main)
	}
	d := newAggregateDelta()
	affected := map[string]bool{}
	physicalNodes := map[string][]*graph.Node{}
	degrees := map[string]bool{}
	for _, scope := range v.scopes {
		if scope.index != nil {
			for _, n := range scope.index.Nodes() {
				affected[n.ID] = true
			}
		} else if scope.name != main {
			// The caller proved this legacy physical scope has <=50k nodes.
			// This build is cached by generation; main is only point-read.
			if err := scanBranchNodes(txn, scope.name, func(n *graph.Node) bool {
				observeLookup(ctx, scope.name)
				tagNodeSource(n, scope.name)
				physicalNodes[scope.name] = append(physicalNodes[scope.name], n)
				affected[n.ID] = true
				return true
			}); err != nil {
				return nil, err
			}
			opts := badger.DefaultIteratorOptions
			it := txn.NewIterator(opts)
			prefix := []byte(prefixEdge + scope.name + ":")
			for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
				var edge graph.Edge
				if err := it.Item().Value(func(data []byte) error { return json.Unmarshal(data, &edge) }); err != nil {
					it.Close()
					return nil, err
				}
				degrees[edge.SourceID], degrees[edge.TargetID] = true, true
			}
			it.Close()
		}
	}
	for path := range v.owners {
		ids, err := lookupIDs(txn, main, "file", path, nil)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			affected[id] = true
		}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		prefix := sharedKey("sf", main, path)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			affected[strings.TrimSuffix(string(it.Item().Key()[len(prefix):]), "\x00")] = true
		}
		it.Close()
	}
	sequence, err := searchNumber(txn, searchKey("sequence", main))
	if err != nil {
		return nil, err
	}
	ordinal := func(id string) (uint64, error) {
		if n, ok := d.ordinals[id]; ok {
			return n, nil
		}
		n, err := searchNumber(txn, searchKey("id", main, id))
		if err != nil {
			return 0, err
		}
		if n == 0 {
			sequence++
			n = sequence
		}
		d.ordinals[id] = n
		d.ids[n] = id
		return n, nil
	}
	packageGroups := map[string][2]string{}
	physical := v.store.PhysicalView(main, []string{main})
	for id := range affected {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := ordinal(id)
		if err != nil {
			return nil, err
		}
		d.excluded.Add(n)
		old, err := getNodeInTxn(txn, main, id)
		if err == nil && old.Type == graph.NodePackage {
			dir := filepath.Dir(old.FilePath)
			packageGroups[packageGroupValue(dir, old.Name)] = [2]string{dir, old.Name}
		}
		visible, e := v.store.GetNode(ctx, id)
		if e == nil && visible != nil {
			d.nodes[id] = visible
			for kind, values := range layers.SearchLookupValues(visible) {
				for _, value := range values {
					d.add(kind, value, n)
				}
			}
			if visible.Type == graph.NodePackage {
				dir := filepath.Dir(visible.FilePath)
				packageGroups[packageGroupValue(dir, visible.Name)] = [2]string{dir, visible.Name}
			}
		}
		degrees[id] = true
		es, e := physical.GetEdges(ctx, id, "")
		if e != nil {
			return nil, e
		}
		for _, edge := range es {
			degrees[edge.SourceID] = true
			degrees[edge.TargetID] = true
		}
	}
	// This is the existing affected-source resolver, never a main edge scan.
	changedSources := map[string]bool{}
	for path := range v.owners {
		changedSources[path] = true
	}
	if !v.physicalAggregate {
		resolved, err := v.buildResolvedEdges(ctx)
		if err != nil {
			return nil, err
		}
		for _, edge := range resolved.Query("", "") {
			degrees[edge.SourceID], degrees[edge.TargetID] = true, true
		}
		for _, path := range resolved.ReplacedPaths() {
			changedSources[path] = true
		}
	}
	// An edge may be owned by a changed file without either endpoint living
	// in that file. Include those endpoints using the owner index.
	for _, path := range slices.Sorted(maps.Keys(changedSources)) {
		ids, err := ownedEdgeIDs(txn, main, path)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			e, err := getEdgeInTxn(txn, main, id)
			if errors.Is(err, badger.ErrKeyNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			degrees[e.SourceID], degrees[e.TargetID] = true, true
		}
		// Older physical edges may have no owner row. Their source file is
		// the resolver's fallback ownership, found through the file index.
		nodeIDs, err := lookupIDs(txn, main, "file", path, nil)
		if err != nil {
			return nil, err
		}
		for _, id := range nodeIDs {
			edges, err := physical.GetEdges(ctx, id, "")
			if err != nil {
				return nil, err
			}
			for _, e := range edges {
				degrees[e.SourceID], degrees[e.TargetID] = true, true
			}
		}
	}
	degreeMask := SearchSet{}
	degreeKind := "valid-degree-bit"
	if v.physicalAggregate {
		degreeKind = "degree-bit"
	}
	d.masks[degreeKind] = degreeMask
	for id := range degrees {
		n, err := ordinal(id)
		if err != nil {
			return nil, err
		}
		degreeMask.Add(n)
		if _, err := v.store.GetNode(ctx, id); err != nil {
			continue
		}
		es, err := v.store.GetEdges(ctx, id, "")
		if err != nil {
			return nil, err
		}
		count := uint64(len(es))
		for bit := 0; bit < 64; bit++ {
			if count&(uint64(1)<<uint(bit)) != 0 {
				d.add(degreeKind, fmt.Sprint(bit), n)
			}
		}
	}
	packageMask := SearchSet{}
	d.masks["canonical-package"] = packageMask
	for _, group := range packageGroups {
		ids, err := lookupIDs(txn, main, "package-group", packageGroupValue(group[0], group[1]), nil)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			n, err := ordinal(id)
			if err != nil {
				return nil, err
			}
			packageMask.Add(n)
		}
		nodes, err := v.store.PackageGroup(ctx, group[0], group[1])
		if err != nil {
			return nil, err
		}
		for _, node := range nodes {
			n, err := ordinal(node.ID)
			if err != nil {
				return nil, err
			}
			packageMask.Add(n)
		}
		if owner := canonicalPackage(nodes); owner != nil {
			n, err := ordinal(owner.ID)
			if err != nil {
				return nil, err
			}
			d.add("canonical-package", "0", n)
		}
	}
	ranks := map[string]int{}
	for i, scope := range v.scopes {
		ranks[scope.name] = i
	}
	for id := range d.nodes {
		d.lexical = append(d.lexical, id)
	}
	sort.Strings(d.lexical)
	d.visible = append([]string(nil), d.lexical...)
	sort.SliceStable(d.visible, func(i, j int) bool {
		return ranks[d.nodes[d.visible[i]].Properties[graph.PropGraphSource]] < ranks[d.nodes[d.visible[j]].Properties[graph.PropGraphSource]]
	})
	if v.physicalAggregate {
		for _, scope := range v.scopes {
			if scope.name == main {
				d.variants = append(d.variants, aggregateScope{scope: main})
				continue
			}
			variant := newAggregateDelta()
			for _, node := range physicalNodes[scope.name] {
				n, err := ordinal(node.ID)
				if err != nil {
					return nil, err
				}
				variant.nodes[node.ID] = node
				for kind, values := range layers.SearchLookupValues(node) {
					for _, value := range values {
						variant.add(kind, value, n)
					}
				}
			}
			variant.sortTerms()
			d.variants = append(d.variants, aggregateScope{scope: scope.name, data: variant})
		}
	}
	d.sortTerms()
	return d, nil
}

func (d *aggregateDelta) sortTerms() {
	d.terms = map[string][]string{}
	for kind, values := range d.columns {
		for value := range values {
			d.terms[kind] = append(d.terms[kind], value)
		}
		sort.Strings(d.terms[kind])
	}
}
