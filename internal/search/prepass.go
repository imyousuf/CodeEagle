package search

import (
	"context"
	"errors"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
	"math"
	"sort"
	"strings"
)

type degreeProvider interface {
	DegreeCounts(context.Context, []string) ([]int, bool, error)
}

type canonicalOwnerKeepKey struct{}

// hybridPrepass preserves kit Hybrid's injection, filters, score arithmetic,
// and stable ties. The degree index replaces per-hit edge materialization.
// Keyword acquisition remains separate so its exact bitmap selection can be
// added without changing this ranking contract.
func hybridPrepass(ctx context.Context, store graph.Store, vs VectorSearcher, query string, opts HybridOptions) (*HybridResult, error) {
	if source, ok := vs.(interface{ KeywordOnly() bool }); ok && source.KeywordOnly() {
		if result, supported, err := aggregatePrepass(ctx, store, query, opts); supported || err != nil {
			return result, err
		}
	}
	if opts.Keep != nil && ctx.Value(canonicalOwnerKeepKey{}) != true {
		// Opaque external predicates can inspect arbitrary node data. Preserve
		// exact legacy filtering; verb paths use only the known owner policy.
		return kitsearch.Hybrid(ctx, store, vs, query, opts)
	}
	if _, ok := store.(degreeProvider); !ok {
		return kitsearch.Hybrid(ctx, store, vs, query, opts)
	}
	if opts.Limit <= 0 {
		opts.Limit = 15
	}
	fetch := opts.Limit * 5
	if len(opts.Types) > 0 || opts.NoDocs {
		fetch = opts.Limit * 10
	}
	fetch = min(fetch, 200)
	results, err := vs.Search(ctx, query, fetch)
	res := &HybridResult{Fetched: fetch}
	if err != nil {
		results = nil
		res.VectorErr = err
	} else {
		res.Stale = vs.StaleInLastSearch()
		res.Examined = res.Stale + len(results)
	}
	keep := func(n *graph.Node) bool {
		return n != nil && (!opts.NoDocs || !DocNodeTypes[n.Type]) &&
			(len(opts.Types) == 0 || opts.Types[n.Type]) &&
			(opts.Package == "" || strings.Contains(strings.ToLower(n.Package), strings.ToLower(opts.Package))) &&
			(opts.Language == "" || strings.EqualFold(n.Language, opts.Language)) &&
			(opts.Keep == nil || opts.Keep(n))
	}
	results = kitsearch.DeduplicateResults(results)
	filtered := results[:0]
	for _, h := range results {
		if keep(h.Node) {
			filtered = append(filtered, h)
		}
	}
	results = filtered
	kw := kitsearch.KeywordSearch(ctx, store, query, opts.Embeddable)
	results, shares := kitsearch.InjectKeywordResults(results, kw, opts.Types, opts.NoDocs, opts.Package, opts.Language)
	if opts.Keep != nil {
		filtered = results[:0]
		for _, h := range results {
			if h.Node != nil && opts.Keep(h.Node) {
				filtered = append(filtered, h)
			}
		}
		results = filtered
	}
	w := kitsearch.DefaultWeights
	if opts.Weights != nil {
		w = *opts.Weights
	}
	results = rankWithDegrees(ctx, store, results, shares, w, opts.Boost)
	if opts.MinScore > 0 {
		filtered = results[:0]
		for _, h := range results {
			if h.Score >= opts.MinScore {
				filtered = append(filtered, h)
			}
		}
		results = filtered
	}
	res.Ranked = len(results)
	res.Results = results[:min(len(results), opts.Limit)]
	return res, nil
}

type aggregateStore interface {
	WithSearchAggregate(context.Context, func(*embedded.SearchAggregate) error) (bool, error)
}

type whereAggregateKey struct{}

// Match the same tokenizer, stem, synonym and bidirectional prefix rules as
// termMatcher. Prefix lookups seek a sorted range of terms in the store.
func whereTermSet(a *embedded.SearchAggregate, term, field string) (embedded.SearchSet, error) {
	m := newTermMatcher([]string{term})
	var probes []layers.SearchProbe
	for value := range m.exact {
		probes = append(probes, layers.SearchProbe{Kind: field + "-word", Value: value})
	}
	for value := range m.stem {
		probes = append(probes, layers.SearchProbe{Kind: field + "-stem", Value: value})
	}
	for value := range m.syn {
		probes = append(probes, layers.SearchProbe{Kind: field + "-syn", Value: value})
	}
	for _, p := range m.prefixTerms {
		probes = append(probes, layers.SearchProbe{Kind: field + "-word", Value: p.prefix, Prefix: true})
		for end := 5; end < len(p.prefix); end++ {
			probes = append(probes, layers.SearchProbe{Kind: field + "-word", Value: p.prefix[:end]})
		}
	}
	return a.Union(probes)
}

func selectWhereAggregate(a *embedded.SearchAggregate, terms []string, opts HybridOptions, allowTests bool, corpus int, pins map[string]bool) ([]*graph.Node, []int, error) {
	eligible, err := a.Column("meta-where", "base", false)
	if err != nil {
		return nil, nil, err
	}
	if allowTests {
		set, err := a.Column("meta-where", "test-file", false)
		if err != nil {
			return nil, nil, err
		}
		eligible = eligible.Or(set)
	}
	if len(opts.Types) > 0 {
		types := embedded.SearchSet{}
		for typ, allowed := range opts.Types {
			if allowed {
				set, err := a.Column("meta-type", string(typ), false)
				if err != nil {
					return nil, nil, err
				}
				types = types.Or(set)
			}
		}
		eligible = eligible.And(types)
	}
	if opts.NoDocs {
		for typ := range DocNodeTypes {
			set, err := a.Column("meta-type", string(typ), false)
			if err != nil {
				return nil, nil, err
			}
			eligible = eligible.Without(set)
		}
	}
	if opts.Language != "" {
		set, err := a.Column("meta-language", strings.ToLower(opts.Language), false)
		if err != nil {
			return nil, nil, err
		}
		eligible = eligible.And(set)
	}
	full := make([]embedded.SearchSet, len(terms))
	df := make([]int, len(terms))
	rare := embedded.SearchSet{}
	matched := embedded.SearchSet{}
	for i, term := range terms {
		set, err := whereTermSet(a, term, "where")
		if err != nil {
			return nil, nil, err
		}
		full[i] = set.And(eligible)
		df[i] = full[i].Count()
		matched = matched.Or(full[i])
		if df[i] > 0 && df[i] <= max(corpus/8, 40) {
			core, err := whereTermSet(a, term, "core")
			if err != nil {
				return nil, nil, err
			}
			rare = rare.Or(core.And(eligible))
		}
	}
	pinned := embedded.SearchSet{}
	for id := range pins {
		ordinal, err := a.Ordinal(id)
		if err != nil {
			return nil, nil, err
		}
		if ordinal != 0 && eligible.Has(ordinal) {
			pinned.Add(ordinal)
		}
	}
	matched = matched.Or(pinned)
	groups := map[float64]embedded.SearchSet{}
	matched.Each(func(id uint64) {
		hits := 0
		for _, set := range full {
			if set.Has(id) {
				hits++
			}
		}
		// The original admission promotes rare core matches only when fewer
		// than two terms match. Pins always precede the unpinned groups.
		isRare := pinned.Has(id) || (hits < 2 && rare.Has(id))
		if !isRare && hits < 2 {
			return
		}
		key := float64(hits)
		if isRare {
			key += float64(len(terms) + 1)
		}
		if groups[key] == nil {
			groups[key] = embedded.SearchSet{}
		}
		groups[key].Add(id)
	})
	var nodes []*graph.Node
	for _, key := range embedded.SortedSearchScores(groups) {
		set := groups[key]
		limit := max(2500-len(nodes), 0)
		var winners []*graph.Node
		if limit > 0 {
			winners, err = a.SelectWhere(set, limit)
			if err != nil {
				return nil, nil, err
			}
		}
		selected := embedded.SearchSet{}
		for _, n := range winners {
			ordinal, err := a.Ordinal(n.ID)
			if err != nil {
				return nil, nil, err
			}
			selected.Add(ordinal)
		}
		extra := set.And(pinned).Without(selected)
		if extra.Count() > 0 {
			more, err := a.SelectWhere(extra, extra.Count())
			if err != nil {
				return nil, nil, err
			}
			winners = append(winners, more...)
		}
		nodes = append(nodes, winners...)
	}
	return nodes, df, nil
}

var errAggregateFallback = errors.New("aggregate requires payload predicate")

// The prepass computes exact credit and centrality from ordinal columns. Only
// the final limit is decoded, in the same ID tie order as kit's injection.
func aggregatePrepass(ctx context.Context, store graph.Store, query string, opts HybridOptions) (*HybridResult, bool, error) {
	provider, ok := store.(aggregateStore)
	if !ok || opts.Package != "" || (opts.Keep != nil && ctx.Value(canonicalOwnerKeepKey{}) != true) {
		return nil, false, nil
	}
	terms := kitsearch.QueryTerms(query)
	for _, term := range terms {
		if len(term) >= 256 {
			return nil, false, nil
		}
	}
	if opts.Limit <= 0 {
		opts.Limit = 15
	}
	fetch := opts.Limit * 5
	if len(opts.Types) > 0 || opts.NoDocs {
		fetch = opts.Limit * 10
	}
	res := &HybridResult{Fetched: min(fetch, 200)}
	supported, err := provider.WithSearchAggregate(ctx, func(a *embedded.SearchAggregate) error {
		exact, positive, scanned, err := a.KeywordMatches(terms, opts.Embeddable)
		if err != nil {
			return err
		}
		types, err := a.Values("meta-type")
		if err != nil {
			return err
		}
		allowed, boost := embedded.SearchSet{}, embedded.SearchSet{}
		for _, value := range types {
			t := graph.NodeType(value)
			set, err := a.Column("meta-type", value, false)
			if err != nil {
				return err
			}
			if (!opts.NoDocs || !DocNodeTypes[t]) && (len(opts.Types) == 0 || opts.Types[t]) {
				allowed = allowed.Or(set)
			}
			if opts.Boost[t] {
				boost = boost.Or(set)
			}
		}
		if opts.Language != "" {
			lang, err := a.Column("meta-language", strings.ToLower(opts.Language), false)
			if err != nil {
				return err
			}
			allowed = allowed.And(lang)
		}
		weights := make([]float64, len(terms))
		candidates := embedded.SearchSet{}
		for i := range terms {
			weights[i] = math.Log(1 + float64(max(scanned, 1))/float64(positive[i].Count()+1))
			candidates = candidates.Or(positive[i])
		}
		candidates = candidates.And(allowed)
		if candidates.Count() > 0 {
			res.Results = make([]Hit, 0)
		}
		if opts.Keep != nil {
			// Only the internal canonical-owner predicate reaches this path.
			packages, err := a.Column("meta-type", string(graph.NodePackage), false)
			if err != nil {
				return err
			}
			owners, err := a.Column("canonical-package", "0", false)
			if err != nil {
				return err
			}
			candidates = candidates.Without(packages.Without(owners))
		}
		degrees, err := a.DegreeColumns()
		if err != nil {
			return err
		}
		degree := func(id uint64) int {
			n := 0
			for bit, set := range degrees {
				if set.Has(id) {
					n |= 1 << uint(bit)
				}
			}
			return n
		}
		maximum := 1
		candidates.Each(func(id uint64) { maximum = max(maximum, degree(id)) })
		w := kitsearch.DefaultWeights
		if opts.Weights != nil {
			w = *opts.Weights
		}
		groups := kitsearch.TermGroups(terms)
		scores := map[float64]embedded.SearchSet{}
		credits := make([]float64, len(terms))
		candidates.Each(func(id uint64) {
			for i := range terms {
				credits[i] = 0
				if positive[i].Has(id) {
					credits[i] = kitsearch.PrefixCredit
				}
				if exact[i].Has(id) {
					credits[i] = 1
				}
			}
			share := kitsearch.ShareOf(credits, weights, groups)
			score := w.Vector * (share * .5)
			score += w.Keyword * share
			if boost.Has(id) {
				score += w.CodeType
			}
			score += w.Centrality * (math.Log1p(float64(degree(id))) / math.Log1p(float64(maximum)))
			if opts.MinScore > 0 && score < opts.MinScore {
				return
			}
			if scores[score] == nil {
				scores[score] = embedded.SearchSet{}
			}
			scores[score].Add(id)
			res.Ranked++
		})
		for _, score := range embedded.SortedSearchScores(scores) {
			nodes, err := a.Select(scores[score], opts.Limit-len(res.Results))
			if err != nil {
				return err
			}
			for _, n := range nodes {
				res.Results = append(res.Results, Hit{Node: n, Score: score})
			}
			if len(res.Results) >= opts.Limit {
				break
			}
		}
		return nil
	})
	if errors.Is(err, errAggregateFallback) {
		return nil, false, nil
	}
	return res, supported, err
}

func rankWithDegrees(ctx context.Context, store graph.Store, hits []Hit, shares map[string]float64, w Weights, boost map[graph.NodeType]bool) []Hit {
	if len(hits) == 0 {
		return hits
	}
	counts := make([]int, len(hits))
	if w.Centrality != 0 {
		ids := make([]string, len(hits))
		for i, h := range hits {
			if h.Node != nil {
				ids[i] = h.Node.ID
			}
		}
		provider, ok := store.(degreeProvider)
		if !ok {
			return kitsearch.Rerank(ctx, store, hits, shares, w, boost)
		}
		var err error
		counts, ok, err = provider.DegreeCounts(ctx, ids)
		if err != nil || !ok {
			return kitsearch.Rerank(ctx, store, hits, shares, w, boost)
		}
	}
	maximum := 1
	for _, n := range counts {
		maximum = max(maximum, n)
	}
	out := append([]Hit(nil), hits...)
	for i, h := range out {
		if h.Node == nil {
			out[i].Score = 0
			continue
		}
		share := shares[h.Node.ID]
		vector := h.Score
		if vector == 0 && share > 0 {
			vector = share * .5
		}
		score := w.Vector * vector
		score += w.Keyword * share
		if boost[h.Node.Type] {
			score += w.CodeType
		}
		centrality := math.Log1p(float64(counts[i])) / math.Log1p(float64(maximum))
		score += w.Centrality * centrality
		out[i].Score = score
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out
}

// Nodes reached through reference indexes existed in the original graph scan
// before the text pass. Restore that order; external vector nodes stay last.
func orderWhereCandidates(store graph.Store, nodes []*graph.Node, external map[string]bool) {
	scopes, ok := store.(interface{ ReadBranches() []string })
	if !ok {
		return
	}
	ranks := map[string]int{}
	for rank, scope := range scopes.ReadBranches() {
		ranks[scope] = rank
	}
	sort.SliceStable(nodes, func(i, j int) bool {
		a, b := nodes[i], nodes[j]
		if external[a.ID] || external[b.ID] {
			return !external[a.ID] && external[b.ID]
		}
		ra, rb := ranks[a.Properties[graph.PropGraphSource]], ranks[b.Properties[graph.PropGraphSource]]
		if ra != rb {
			return ra < rb
		}
		return a.ID < b.ID
	})
}

type whereCandidateStore interface {
	WhereCandidates(context.Context, []layers.SearchProbe) ([]*graph.Node, int, error)
}

func whereCandidateNodes(ctx context.Context, s graph.Store, terms, idents []string) ([]*graph.Node, int, bool, error) {
	idx, ok := s.(whereCandidateStore)
	if readyStore, has := s.(interface {
		SearchIndexReady(context.Context) (bool, error)
	}); has && ok {
		ready, err := readyStore.SearchIndexReady(ctx)
		if err != nil {
			return nil, 0, false, err
		}
		ok = ready
	}
	if !ok {
		nodes, err := s.QueryNodes(ctx, graph.NodeFilter{})
		return nodes, len(nodes), false, err
	}
	m := newTermMatcher(terms)
	seen := map[layers.SearchProbe]bool{}
	var probes []layers.SearchProbe
	add := func(kind, value string, prefix bool) {
		value = layers.SearchBucket(value)
		p := layers.SearchProbe{Kind: kind, Value: value, Prefix: prefix}
		if value != "" && !seen[p] {
			seen[p] = true
			probes = append(probes, p)
		}
	}
	for value := range m.exact {
		add("where-word", value, false)
	}
	for value := range m.stem {
		add("where-stem", value, false)
	}
	for value := range m.syn {
		add("where-syn", value, false)
	}
	for _, p := range m.prefixTerms {
		add("where-word", p.prefix, true)
		for end := 5; end < len(p.prefix); end++ {
			add("where-word", p.prefix[:end], false)
		}
	}
	for _, iq := range parseIdents(idents) {
		add("where-name", iq.full, false)
		add("where-name", iq.name, false)
		if iq.multi {
			add("where-canon", iq.canon, false)
		}
		add("where-call", iq.name, false)
	}
	nodes, count, err := idx.WhereCandidates(ctx, probes)
	return nodes, count, true, err
}
