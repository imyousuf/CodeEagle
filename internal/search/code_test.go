package search

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
	"testing"
)

type packageGuard struct {
	*embedded.BranchStore
	broad int
}

type pendingPackageGroups struct{ *packageGuard }

func (pendingPackageGroups) PackageGroupsReady(context.Context) (bool, error) { return false, nil }

func (s *packageGuard) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	if f.Type == graph.NodePackage && f.FilePath == "" && f.NamePattern == "" && f.Package == "" {
		s.broad++
	}
	return s.BranchStore.QueryNodes(ctx, f)
}

type keywordOnlyVectors struct{ fakeVectors }

func (keywordOnlyVectors) KeywordOnly() bool { return true }

func TestKeywordOnlyCanonicalOwnersUseGroups(t *testing.T) {
	s, err := embedded.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := WithWhere(context.Background())
	for i := 0; i < 100; i++ {
		if err := s.AddNode(ctx, &graph.Node{ID: fmt.Sprintf("unrelated%d", i), Type: graph.NodePackage, Name: "unrelated", FilePath: fmt.Sprintf("unrelated%d/a.go", i)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []*graph.Node{
		{ID: "a", Type: graph.NodePackage, Name: "retry", FilePath: "p/a.go", Properties: map[string]string{"summary_owner": "z"}},
		{ID: "z", Type: graph.NodePackage, Name: "retry", FilePath: "p/z.go"},
		{ID: "other", Type: graph.NodePackage, Name: "retry", FilePath: "other/a.go"},
		{ID: "external-test", Type: graph.NodePackage, Name: "retry_test", FilePath: "p/test.go"},
	} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	guard := &packageGuard{BranchStore: s}
	for _, query := range []string{"retry", "nothing"} {
		opts := HybridOptions{Limit: 10, Boost: CodeNodeTypes}
		want, err := hybridPackages(ctx, struct{ graph.Store }{s}, &keywordOnlyVectors{}, query, opts)
		if err != nil {
			t.Fatal(err)
		}
		got, err := hybridPackages(ctx, guard, &keywordOnlyVectors{}, query, opts)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(want)
		b, _ := json.Marshal(got)
		if string(a) != string(b) {
			t.Fatalf("got %s\nwant %s", b, a)
		}
	}
	if guard.broad != 0 {
		t.Fatalf("scanned all packages %d times", guard.broad)
	}
	_, err = hybridPackages(ctx, pendingPackageGroups{guard}, &keywordOnlyVectors{}, "retry", HybridOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if guard.broad != 1 {
		t.Fatalf("pending upgrade used %d owner scans, want one", guard.broad)
	}
}

func BenchmarkKeywordOnlyPackageOwners(b *testing.B) {
	s, err := embedded.NewStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	ctx := WithWhere(context.Background())
	for i := 0; i < 5000; i++ {
		if err := s.AddNode(ctx, &graph.Node{ID: fmt.Sprint(i), Type: graph.NodePackage, Name: "main", FilePath: fmt.Sprintf("service%d/main.go", i)}); err != nil {
			b.Fatal(err)
		}
	}
	for _, indexed := range []bool{false, true} {
		b.Run(fmt.Sprintf("indexed=%t", indexed), func(b *testing.B) {
			b.ReportAllocs()
			var vectors VectorSearcher = &fakeVectors{}
			if indexed {
				vectors = &keywordOnlyVectors{}
			}
			for i := 0; i < b.N; i++ {
				if _, err := hybridPackages(ctx, s, vectors, "missingname", HybridOptions{Limit: 10}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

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
