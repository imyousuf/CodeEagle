package codeverbs

import (
	"context"
	"path/filepath"

	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func init() {
	register("explain", "Read a definition with callees, caller counts, tests and its package card", handler("explain", explain))
}
func explain(ctx context.Context, s graph.Store, nodes []*graph.Node, r Request, name string) (Entry, error) {
	r.Body = true
	e, err := define(ctx, s, nodes, r, name)
	if err != nil {
		return e, err
	}
	// Ambiguous names stay ambiguous: never merge unrelated implementations.
	targets := definitions(nodes, name, r.In)
	if len(targets) != 1 {
		return e, nil
	}
	target := targets[0]
	byID := map[string]*graph.Node{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	edges, err := s.GetEdges(ctx, target.ID, graph.EdgeCalls)
	if err != nil {
		return e, err
	}
	callers, callees := map[string]search.SymbolHit{}, map[string]search.SymbolHit{}
	for _, edge := range edges {
		if edge.SourceID == target.ID {
			if n := byID[edge.TargetID]; n != nil {
				h := hit(n)
				h.Confidence = edge.Properties["confidence"]
				callees[n.ID] = h
			}
		}
		if edge.TargetID == target.ID {
			if n := byID[edge.SourceID]; n != nil {
				h := hit(n)
				h.Confidence = edge.Properties["confidence"]
				callers[n.ID] = h
			}
		}
	}
	list := func(m map[string]search.SymbolHit) []search.SymbolHit {
		var out []search.SymbolHit
		for _, h := range m {
			out = append(out, h)
			e.Files = append(e.Files, h.FilePath)
		}
		return out
	}
	e.Sections = append(e.Sections, section("callees", list(callees), r.Limit), section("callers (top 5)", list(callers), 5))
	tests, err := testHits(ctx, s, nodes, targets)
	if err != nil {
		return e, err
	}
	for _, h := range tests {
		e.Files = append(e.Files, h.FilePath)
	}
	e.Sections = append(e.Sections, section("tests", tests, r.Limit))
	p, err := packageView(ctx, s, nodes, r, filepath.ToSlash(filepath.Dir(target.FilePath)))
	if err != nil {
		return e, err
	}
	for _, pkg := range p.Packages {
		if target.Package == "" || pkg.Node.Name == target.Package {
			e.Packages = append(e.Packages, pkg)
		}
	}
	return e, nil
}
