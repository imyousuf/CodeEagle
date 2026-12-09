package codeverbs

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func init() {
	register("tests", "Find Tests edges, test callers and explicitly labelled name-based test candidates", handler("tests", testsView))
}
func isTest(n *graph.Node) bool {
	p := strings.ToLower(filepath.ToSlash(n.FilePath))
	base := filepath.Base(p)
	return n.Type == graph.NodeTestFunction || n.Type == graph.NodeTestFile || strings.HasSuffix(base, "_test.go") || strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") || strings.Contains("/"+p, "/tests/") || strings.Contains("/"+p, "/__tests__/")
}
func testsView(ctx context.Context, s graph.Store, nodes []*graph.Node, r Request, name string) (Entry, error) {
	targets := definitions(nodes, name, r.In)
	for _, n := range nodes {
		if n.FilePath == name && (r.In == "" || under(n.FilePath, r.In)) {
			targets = append(targets, n)
		}
	}
	hits, e := testHits(ctx, s, nodes, targets)
	if e != nil {
		return Entry{}, e
	}
	entry := Entry{Target: name, Total: len(hits)}
	for _, h := range hits {
		entry.Files = append(entry.Files, h.FilePath)
	}
	entry.Sections = []Section{section("tests", hits, r.Limit)}
	return entry, nil
}
func testHits(ctx context.Context, s graph.Store, nodes, targets []*graph.Node) ([]search.SymbolHit, error) {
	found := map[string]search.SymbolHit{}
	byID := map[string]*graph.Node{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	for _, target := range targets {
		for _, typ := range []graph.EdgeType{graph.EdgeTests, graph.EdgeCalls} {
			edges, e := s.GetEdges(ctx, target.ID, typ)
			if e != nil {
				return nil, e
			}
			for _, edge := range edges {
				if edge.TargetID != target.ID {
					continue
				}
				src := byID[edge.SourceID]
				if src == nil || !isTest(src) {
					continue
				}
				h := hit(src)
				h.Via = string(typ)
				h.Confidence = edge.Properties["confidence"]
				if h.Confidence == "" {
					h.Confidence = "static"
				}
				found[src.ID] = h
			}
		}
		for _, n := range nodes {
			if !isTest(n) || filepath.Dir(n.FilePath) != filepath.Dir(target.FilePath) {
				continue
			}
			match := false
			if symbol(n) && symbol(target) {
				for _, prefix := range []string{"Test", "Benchmark", "Example", "Fuzz", "test_", "test"} {
					if !strings.HasPrefix(n.Name, prefix) {
						continue
					}
					rest := strings.TrimPrefix(n.Name, prefix)
					for _, candidate := range append(strings.Split(rest, "_"), rest, strings.ReplaceAll(rest, "_", ".")) {
						if strings.EqualFold(candidate, target.Name) || strings.EqualFold(candidate, target.QualifiedName) {
							match = true
						}
					}
				}
			}
			if target.Type == graph.NodeFile || target.Type == graph.NodeTestFile {
				base := filepath.Base(n.FilePath)
				base = strings.TrimPrefix(base, "test_")
				base = strings.ReplaceAll(base, "_test.", ".")
				base = strings.ReplaceAll(base, ".test.", ".")
				base = strings.ReplaceAll(base, ".spec.", ".")
				match = base == filepath.Base(target.FilePath)
			}
			if match {
				if _, ok := found[n.ID]; !ok {
					h := hit(n)
					h.Via = "name"
					h.Confidence = "low"
					h.Resolved = false
					found[n.ID] = h
				}
			}
		}
	}
	var hits []search.SymbolHit
	for _, h := range found {
		hits = append(hits, h)
	}
	return hits, nil
}
