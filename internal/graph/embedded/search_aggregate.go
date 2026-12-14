package embedded

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// SearchSet operations touch compressed ordinal sets, never graph payloads.
type SearchSet map[uint64]searchBitmap

func (s SearchSet) Count() int {
	n := 0
	for _, b := range s {
		n += b.count()
	}
	return n
}
func (s SearchSet) Has(n uint64) bool { return s[n/searchBlockSize].has(int(n % searchBlockSize)) }
func (s SearchSet) Add(n uint64) {
	b := s[n/searchBlockSize]
	b.set(int(n % searchBlockSize))
	s[n/searchBlockSize] = b
}
func (s SearchSet) Each(fn func(uint64)) {
	for number, b := range s {
		b.each(func(bit int) bool { fn(number*searchBlockSize + uint64(bit)); return true })
	}
}
func (s SearchSet) And(other SearchSet) SearchSet {
	out := SearchSet{}
	for n, b := range s {
		v := b.and(other[n])
		if v.count() > 0 {
			out[n] = v
		}
	}
	return out
}
func (s SearchSet) Without(other SearchSet) SearchSet {
	out := SearchSet{}
	for n, b := range s {
		v := b.andNot(other[n])
		if v.count() > 0 {
			out[n] = v
		}
	}
	return out
}
func (s SearchSet) Or(other SearchSet) SearchSet {
	out := SearchSet{}
	for n, b := range s {
		out[n] = b
	}
	for n, b := range other {
		out[n] = out[n].or(b)
	}
	return out
}

// SearchAggregate is valid only inside WithSearchAggregate's callback.
type SearchAggregate struct {
	store   *BranchStore
	ctx     context.Context
	txn     *badger.Txn
	scope   string
	layered bool
	columns map[string]SearchSet
	delta   *aggregateDelta
	ranks   map[string]int
	local   *aggregateDelta
	keyword []keywordScope
}

// Context carries the same read transaction as the aggregate columns.
func (a *SearchAggregate) Context() context.Context { return a.ctx }

func (a *SearchAggregate) Column(kind, value string, prefix bool) (SearchSet, error) {
	if a.local != nil {
		return a.local.column(kind, value, prefix), nil
	}
	key := fmt.Sprintf("%t\x00%s\x00%s", prefix, kind, value)
	if v, ok := a.columns[key]; ok {
		return v, nil
	}
	if len(a.keyword) > 0 && (kind == "meta-type" || kind == "meta-language") {
		set := SearchSet{}
		for _, scope := range a.keyword {
			part, err := scope.view.Column(kind, value, prefix)
			if err != nil {
				return nil, err
			}
			set = set.Or(part.And(scope.selected))
		}
		a.columns[key] = set
		return set, nil
	}
	blocks, err := searchBlocks(a.txn, a.scope, []layers.SearchProbe{{Kind: kind, Value: value, Prefix: prefix}})
	if err != nil {
		return nil, err
	}
	set := SearchSet(blocks)
	if a.delta != nil {
		set = set.Without(a.delta.excluded).Without(a.delta.masks[kind]).Or(a.delta.column(kind, value, prefix))
	}
	a.columns[key] = set
	return set, nil
}
func (a *SearchAggregate) Union(probes []layers.SearchProbe) (SearchSet, error) {
	out := SearchSet{}
	for _, p := range probes {
		s, err := a.Column(p.Kind, p.Value, p.Prefix)
		if err != nil {
			return nil, err
		}
		out = out.Or(s)
	}
	return out, nil
}
func (a *SearchAggregate) Values(kind string) ([]string, error) {
	if a.local != nil {
		return a.local.terms[kind], nil
	}
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false
	it := a.txn.NewIterator(opts)
	defer it.Close()
	base := searchKey("posting", a.scope, kind)
	var values []string
	for it.Seek(base); it.ValidForPrefix(base); {
		rest := string(it.Item().Key()[len(base):])
		value, _, ok := strings.Cut(rest, "\x00")
		if !ok {
			return nil, fmt.Errorf("invalid aggregate term key")
		}
		values = append(values, value)
		end := append(searchKey("posting", a.scope, kind), []byte(value+"\x01")...)
		it.Seek(end)
	}
	if a.delta != nil {
		seen := map[string]bool{}
		for _, value := range values {
			seen[value] = true
		}
		for value := range a.delta.columns[kind] {
			if !seen[value] {
				seen[value] = true
				values = append(values, value)
			}
		}
		for _, variant := range a.delta.variants {
			if variant.data == nil {
				continue
			}
			for value := range variant.data.columns[kind] {
				if !seen[value] {
					seen[value] = true
					values = append(values, value)
				}
			}
		}
		sort.Strings(values)
	}
	return values, nil
}
func (a *SearchAggregate) Ordinal(id string) (uint64, error) {
	if a.delta != nil {
		if ordinal, ok := a.delta.ordinals[id]; ok {
			return ordinal, nil
		}
	}
	return searchNumber(a.txn, searchKey("id", a.scope, id))
}
func (a *SearchAggregate) Select(set SearchSet, limit int) ([]*graph.Node, error) {
	return a.selectOrdered(set, limit, false)
}
func (a *SearchAggregate) SelectWhere(set SearchSet, limit int) ([]*graph.Node, error) {
	return a.selectOrdered(set, limit, true)
}
func (a *SearchAggregate) selectOrdered(set SearchSet, limit int, scopeOrder bool) ([]*graph.Node, error) {
	if limit <= 0 || set.Count() == 0 {
		return nil, nil
	}
	mainSet := set
	if a.delta != nil {
		mainSet = set.Without(a.delta.excluded)
	}
	ids, err := selectSearchOrder(a.txn, a.scope, mainSet, limit)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		id   string
		rank int
	}
	var choices []candidate
	for _, ordinal := range ids {
		if err := a.ctx.Err(); err != nil {
			return nil, err
		}
		item, err := a.txn.Get(searchKey("ordinal", a.scope, fmt.Sprintf("%016x", ordinal)))
		if err != nil {
			return nil, err
		}
		var id string
		if err := item.Value(func(data []byte) error { id = string(data); return nil }); err != nil {
			return nil, err
		}
		choices = append(choices, candidate{id, a.ranks[a.scope]})
	}
	if a.delta != nil {
		ordered := a.delta.lexical
		if scopeOrder {
			ordered = a.delta.visible
		}
		count := 0
		for _, id := range ordered {
			if set.Has(a.delta.ordinals[id]) {
				choices = append(choices, candidate{id, a.ranks[a.delta.nodes[id].Properties[graph.PropGraphSource]]})
				count++
				if count >= limit {
					break
				}
			}
		}
	}
	sort.Slice(choices, func(i, j int) bool {
		if scopeOrder && choices[i].rank != choices[j].rank {
			return choices[i].rank < choices[j].rank
		}
		return choices[i].id < choices[j].id
	})
	if len(choices) > limit {
		choices = choices[:limit]
	}
	out := make([]*graph.Node, 0, len(choices))
	for _, choice := range choices {
		var n *graph.Node
		var err error
		if len(a.keyword) > 0 {
			ordinal, e := a.Ordinal(choice.id)
			if e != nil {
				return nil, e
			}
			n, err = a.keywordNode(choice.id, ordinal)
		} else {
			n, err = a.store.GetNode(a.ctx, choice.id)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}
func (a *SearchAggregate) DegreeColumns() (map[int]SearchSet, error) {
	kind := "degree-bit"
	if a.layered {
		kind = "valid-degree-bit"
	}
	values, err := a.Values(kind)
	if err != nil {
		return nil, err
	}
	out := map[int]SearchSet{}
	for _, value := range values {
		var bit int
		if _, err := fmt.Sscan(value, &bit); err != nil {
			return nil, err
		}
		set, err := a.Column(kind, value, false)
		if err != nil {
			return nil, err
		}
		out[bit] = set
	}
	return out, nil
}
func (a *SearchAggregate) Layered() bool { return a.layered }

// Layer overlays need their own aggregate deltas; unsupported snapshots keep
// exact legacy acquisition until those deltas are available.
func (s *BranchStore) WithSearchAggregate(ctx context.Context, fn func(*SearchAggregate) error) (bool, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	ready, err := s.SearchIndexReady(ctx)
	if err != nil || !ready {
		return false, err
	}
	v, err := s.layerView(ctx)
	if err != nil {
		return false, err
	}
	var physical []string
	if v != nil {
		for _, scope := range v.scopes {
			if scope.index == nil {
				physical = append(physical, scope.name)
			}
		}
	} else {
		physical = s.readBranches
	}
	supported := false
	err = s.read(ctx, func(txn *badger.Txn) error {
		active := ""
		counts := map[string]int{}
		for _, scope := range physical {
			n, err := scopeCardinality(txn, map[string]bool{scope: true}, false)
			if err != nil {
				return err
			}
			counts[scope] = n
			if n > 0 && scope != MeetingScope && scope != RelationScope && n >= counts[active] {
				active = scope
			}
		}
		// Administrative views can reverse scope precedence. Keep the main
		// corpus indexed in that case too; normally it is also the largest
		// physical scope, regardless of the repository's default-branch name.
		for _, scope := range []string{"master", "main"} {
			if counts[scope] > 0 {
				active = scope
			}
		}
		if active == "" {
			if len(physical) == 0 {
				return nil
			}
			active = physical[0]
		}
		// Main stays indexed. Small legacy physical branches can build a
		// generation-cached delta; large legacy branches retain the exact
		// fallback until a persisted multi-scope projection is introduced.
		needsDelta := v != nil && len(v.owners) > 0
		for scope, n := range counts {
			if scope == active {
				continue
			}
			if n > 50000 {
				return nil
			}
			needsDelta = needsDelta || n > 0
		}
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		for _, scope := range physical {
			if scope != active {
				p := []byte(prefixEdge + scope + ":")
				it.Seek(p)
				if it.ValidForPrefix(p) {
					needsDelta = true
				}
			}
		}
		it.Close()
		supported = true
		a := &SearchAggregate{store: s, ctx: ctx, txn: txn, scope: active, layered: v != nil, columns: map[string]SearchSet{}, ranks: map[string]int{}}
		if needsDelta && v == nil {
			v = s.physicalAggregateView(physical)
		}
		for rank, scope := range s.readBranches {
			a.ranks[scope] = rank
		}
		if v != nil {
			for rank, scope := range v.scopes {
				a.ranks[scope.name] = rank
			}
			if needsDelta {
				a.delta, err = v.searchDelta(ctx, txn, active)
				if err != nil {
					return err
				}
			}
		}
		return fn(a)
	})
	return supported, err
}

func SortedSearchScores(groups map[float64]SearchSet) []float64 {
	scores := make([]float64, 0, len(groups))
	for score := range groups {
		scores = append(scores, score)
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(scores)))
	return scores
}
