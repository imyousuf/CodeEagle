package search

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
	"testing"
)

func TestCanonicalPackages(t *testing.T) {
	a := &graph.Node{ID: "a", Type: graph.NodePackage, Name: "p", FilePath: "p/a.go", Properties: map[string]string{"summary_owner": "z"}}
	z := &graph.Node{ID: "z", Type: graph.NodePackage, Name: "p", FilePath: "p/z.go", Properties: map[string]string{"package_card": "{}"}}
	other := &graph.Node{ID: "other", Type: graph.NodePackage, Name: "p", FilePath: "other/a.go"}
	testpkg := &graph.Node{ID: "test", Type: graph.NodePackage, Name: "p_test", FilePath: "p/a_test.go"}
	fn := &graph.Node{ID: "fn", Type: graph.NodeFunction, Name: "F", FilePath: "p/a.go"}
	got := CanonicalPackages([]*graph.Node{a, fn, z, other, testpkg})
	if len(got) != 4 || got[0].ID != "z" || got[1] != fn {
		t.Fatalf("canonical nodes: %+v", got)
	}
	hits := DeduplicateResults([]Hit{{Node: a, Score: .9}, {Node: z, Score: .2}, {Node: fn, Score: .3}})
	if len(hits) != 2 || hits[0].Node.ID != "z" || hits[0].Score != .9 {
		t.Fatalf("canonical hits: %+v", hits)
	}
	if a.Properties["summary_owner"] != "z" {
		t.Fatal("mutated original")
	}
}

func TestPackageSearchDedupeBeforeLimit(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	a := &graph.Node{ID: "a", Type: graph.NodePackage, Name: "retry", FilePath: "p/a.go", Properties: map[string]string{"summary_owner": "z"}}
	z := &graph.Node{ID: "z", Type: graph.NodePackage, Name: "retry", FilePath: "p/z.go", Properties: map[string]string{"package_card": "{}"}}
	b := &graph.Node{ID: "b", Type: graph.NodePackage, Name: "retry", FilePath: "b/b.go"}
	for _, n := range []*graph.Node{a, z, b} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	k := dedupeKeywords(ctx, s, &Keywords{Hits: map[string]*KeywordResult{"a": {Node: a, Share: .9}, "b": {Node: b, Share: .8}}})
	if len(k.Hits) != 2 || k.Hits["z"] == nil {
		t.Fatalf("keywords %+v", k.Hits)
	}
	v := &fakeVectors{results: []Hit{{Node: a, Score: .9}, {Node: z, Score: .8}, {Node: b, Score: .7}}}
	r, err := Hybrid(ctx, s, v, "retry", HybridOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Results) != 2 || r.Ranked != 2 {
		t.Fatalf("lost package behind duplicates: %+v", r)
	}
	for _, h := range r.Results {
		if h.Node.ID == "a" {
			t.Fatal("noncanonical package")
		}
	}
}
