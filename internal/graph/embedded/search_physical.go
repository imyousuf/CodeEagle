package embedded

import (
	"fmt"
	"maps"
	"strings"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Small legacy physical branches are cached once per generation. Their
// columns share main's ordinal space, so query-time composition is set algebra.
type aggregateScope struct {
	scope string
	data  *aggregateDelta
}
type keywordScope struct {
	view     *SearchAggregate
	selected SearchSet
}

// KeywordMatches preserves physical QueryNodes' match-before-shadowing rule.
// A nonmatching upper version does not hide a matching lower version. Package
// matches add credit, but the first accepted name/package owns the payload.
func (a *SearchAggregate) KeywordMatches(terms []string, embeddable func(graph.NodeType) bool) ([]SearchSet, []SearchSet, int, error) {
	views := []*SearchAggregate{a}
	physical := a.delta != nil && len(a.delta.variants) > 0
	if physical {
		views = nil
		for _, scope := range a.delta.variants {
			views = append(views, &SearchAggregate{store: a.store, ctx: a.ctx, txn: a.txn, scope: scope.scope, local: scope.data, columns: map[string]SearchSet{}})
		}
	}
	exact, positive := make([]SearchSet, len(terms)), make([]SearchSet, len(terms))
	for i := range terms {
		exact[i], positive[i] = SearchSet{}, SearchSet{}
	}
	accepted := SearchSet{}
	named := SearchSet{}
	selected := make([]SearchSet, len(views))
	allowed := make([]SearchSet, len(views))
	count := 0
	for rank, view := range views {
		all, err := view.Column("meta-all", "1", false)
		if err != nil {
			return nil, nil, 0, err
		}
		count += all.Count() - all.And(named).Count()
		allowed[rank] = all
		if embeddable != nil {
			allowed[rank] = SearchSet{}
			types, err := view.Values("meta-type")
			if err != nil {
				return nil, nil, 0, err
			}
			for _, typ := range types {
				if !embeddable(graph.NodeType(typ)) {
					continue
				}
				set, err := view.Column("meta-type", typ, false)
				if err != nil {
					return nil, nil, 0, err
				}
				allowed[rank] = allowed[rank].Or(set)
			}
		}
		xs, ps := make([]SearchSet, len(terms)), make([]SearchSet, len(terms))
		matches := SearchSet{}
		for i, term := range terms {
			var err error
			xs[i], err = view.Column("kw-word", term, false)
			if err != nil {
				return nil, nil, 0, err
			}
			ps[i] = xs[i]
			if len(term) >= 4 {
				ps[i], err = view.Column("kw-word", term, true)
				if err != nil {
					return nil, nil, 0, err
				}
			}
			matches = matches.Or(ps[i])
		}
		chosen := matches.Without(named)
		named = named.Or(matches)
		chosen = chosen.And(allowed[rank])
		selected[rank] = chosen
		accepted = accepted.Or(chosen)
		for i := range terms {
			exact[i] = exact[i].Or(xs[i].And(chosen))
			positive[i] = positive[i].Or(ps[i].And(chosen))
		}
	}
	for i, term := range terms {
		seen := SearchSet{}
		for rank, view := range views {
			set, err := view.Column("kw-package", term, false)
			if err != nil {
				return nil, nil, 0, err
			}
			chosen := set.Without(seen).And(allowed[rank])
			seen = seen.Or(set)
			exact[i], positive[i] = exact[i].Or(chosen), positive[i].Or(chosen)
			selected[rank] = selected[rank].Or(chosen.Without(accepted))
			accepted = accepted.Or(chosen)
		}
	}
	if physical {
		for i, view := range views {
			a.keyword = append(a.keyword, keywordScope{view, selected[i]})
		}
		// Metadata now belongs to the first accepted variant, rather than
		// the first visible physical version used by where's text pass.
		clear(a.columns)
	}
	return exact, positive, count, nil
}

func (a *SearchAggregate) keywordNode(id string, ordinal uint64) (*graph.Node, error) {
	for _, scope := range a.keyword {
		if !scope.selected.Has(ordinal) {
			continue
		}
		if scope.view.local != nil {
			n := *scope.view.local.nodes[id]
			n.Properties, n.Metrics = maps.Clone(n.Properties), maps.Clone(n.Metrics)
			return &n, nil
		}
		observeLookup(a.ctx, scope.view.scope)
		n, err := getNodeInTxn(a.txn, scope.view.scope, id)
		if err == nil {
			tagNodeSource(n, scope.view.scope)
		}
		return n, err
	}
	return nil, fmt.Errorf("keyword winner %s has no selected scope", id)
}

func (s *BranchStore) physicalAggregateView(scopes []string) *maskedView {
	key := fmt.Sprintf("aggregate\x00%t\x00%s\x00%s", s.physical, s.writeBranch, strings.Join(scopes, "\x00"))
	r := s.layerRuntime
	if r == nil {
		r = &layerRuntime{}
	}
	r.physicalMu.Lock()
	defer r.physicalMu.Unlock()
	if v := r.physicalViews[key]; v != nil {
		return v
	}
	v := &maskedView{store: s, runtime: r, owners: map[string]int{}, physicalAggregate: true}
	for _, scope := range scopes {
		v.scopes = append(v.scopes, readScope{name: scope})
	}
	if r.physicalViews == nil {
		r.physicalViews = map[string]*maskedView{}
	}
	if len(r.physicalViews) >= 4 {
		for old := range r.physicalViews {
			delete(r.physicalViews, old)
			break
		}
	}
	r.physicalViews[key] = v
	return v
}
