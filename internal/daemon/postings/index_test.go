package postings

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	search "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

func testIndex(t *testing.T) (*embedded.BranchStore, *Index) {
	t.Helper()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main", embedded.MeetingScope})
	if err != nil {
		t.Fatal(err)
	}
	i, err := New(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { i.Close(); s.Close() })
	return s, i
}
func equalSearch(t *testing.T, ctx context.Context, s *embedded.BranchStore, i *Index, q string) {
	t.Helper()
	if err := s.Snapshot(ctx, func(ctx context.Context) error {
		a := search.KeywordSearch(ctx, s, q, nil)
		b := search.KeywordSearch(search.WithCandidates(ctx, i.Candidates), s, q, nil)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("%q scan=%+v postings=%+v", q, a, b)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
func TestPostingsParityAcrossScopesAndWrites(t *testing.T) {
	s, i := testIndex(t)
	ctx := context.Background()
	for _, scope := range []string{"main", "feature", embedded.MeetingScope} {
		v := s.View(scope, []string{scope})
		for j, name := range []string{"authentication HTTPClient", "generic", "caféRouter", "Auth Handler"} {
			if scope == "feature" && j == 0 {
				name = "renamed"
			}
			n := &graph.Node{ID: fmt.Sprint(j), Name: name, Type: graph.NodeFunction, Package: []string{"llm", "auth", "foo", "llm"}[j], FilePath: fmt.Sprintf("%d.go", j)}
			if err := v.AddNode(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
	}
	view := s.View("feature", []string{"feature", "main", embedded.MeetingScope, "main"})
	for _, q := range []string{"auth", "authentication llm", "http client", "café", "zzzz", "foo llm auth", "a"} {
		equalSearch(t, ctx, view, i, q)
	}
	if err := s.ReplaceFile(ctx, "0.go", []*graph.Node{{ID: "new", Name: "Authentication HTTP", Type: graph.NodeFunction, FilePath: "0.go"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteNode(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	equalSearch(t, ctx, view, i, "auth llm http")
	if err := s.DeleteByBranch("feature"); err != nil {
		t.Fatal(err)
	}
	equalSearch(t, ctx, view, i, "auth llm http")
}

func TestRequestDoesNotRebuildVocabularyAfterWrite(t *testing.T) {
	s, i := testIndex(t)
	ctx := context.Background()
	if err := s.AddNode(ctx, &graph.Node{ID: "n", Name: "ChangedName", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	if i.scopes["main"].vocabulary != nil {
		t.Fatal("fixture needs an invalidated vocabulary")
	}
	c, err := i.Candidates(ctx, s, []string{"changed"})
	if err != nil || c == nil || len(c.Names) != 1 {
		t.Fatalf("candidates: %+v %v", c, err)
	}
	if i.scopes["main"].vocabulary != nil {
		t.Fatal("request sorted the whole scope vocabulary")
	}
}
func TestOlderSnapshotFallsBackAndReturnedNodesAreOwned(t *testing.T) {
	s, i := testIndex(t)
	ctx := context.Background()
	if err := s.AddNode(ctx, &graph.Node{ID: "f", Name: "Before", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	err := s.Snapshot(ctx, func(old context.Context) error {
		if err := s.UpdateNode(ctx, &graph.Node{ID: "f", Name: "After", Type: graph.NodeFunction}); err != nil {
			return err
		}
		c, err := i.Candidates(old, s, []string{"before"})
		if err != nil || c == nil || len(c.Names) != 1 || c.Names[0].Name != "Before" {
			t.Fatalf("old snapshot used new postings: %+v %v", c, err)
		}
		equalSearch(t, old, s, i, "before")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := i.Candidates(ctx, s, []string{"after"})
	if err != nil || c == nil || len(c.Names) != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	c.Names[0].Name = "mutated"
	equalSearch(t, ctx, s, i, "after")
}
func TestConcurrentSnapshotsAndWrites(t *testing.T) {
	s, i := testIndex(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 50; j++ {
			if err := s.AddNode(ctx, &graph.Node{ID: fmt.Sprint(j), Name: "Auth Handler", Type: graph.NodeFunction}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for j := 0; j < 50; j++ {
		equalSearch(t, ctx, s, i, "auth handler")
	}
	wg.Wait()
}

func TestCommitBeforeDeliveryFallsBackToItsSnapshot(t *testing.T) {
	s, i := testIndex(t)
	ctx := context.Background()
	i.stop()
	committed, deliver := make(chan struct{}), make(chan struct{})
	i.stop = s.OnCommitted(func(c embedded.NodeChange) { close(committed); <-deliver; i.apply(c) })
	done := make(chan error, 1)
	go func() { done <- s.AddNode(ctx, &graph.Node{ID: "new", Name: "Published", Type: graph.NodeFunction}) }()
	<-committed
	// The database has published, but its notification has not been applied.
	if err := s.Snapshot(ctx, func(ctx context.Context) error {
		c, err := i.Candidates(ctx, s, []string{"published"})
		if err != nil || c == nil || len(c.Names) != 1 || c.Names[0].Name != "Published" {
			t.Errorf("used stale generation: %+v %v", c, err)
		}
		kw := search.KeywordSearch(search.WithCandidates(ctx, i.Candidates), s, "published", nil)
		if len(kw.Hits) != 1 {
			t.Errorf("scan missed committed node: %+v", kw)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
	close(deliver)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	c, err := i.Candidates(ctx, s, []string{"published"})
	if err != nil || c == nil || len(c.Names) != 1 {
		t.Fatalf("delivery not applied: %+v %v", c, err)
	}
}

func TestStartupAndLazyExistingBranch(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, name := range []string{"main", "feature"} {
		if err := s.View(name, []string{name}).AddNode(ctx, &graph.Node{ID: name, Name: "Auth", Type: graph.NodeFunction}); err != nil {
			t.Fatal(err)
		}
	}
	i, err := New(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	view := s.View("feature", []string{"feature", "main"})
	c, err := i.Candidates(ctx, view, []string{"auth"})
	if err != nil || c == nil || len(c.Names) != 2 {
		t.Fatalf("lazy branch: %+v %v", c, err)
	}
	// Edge-only publications must advance generations without losing nodes.
	if err := s.AddEdge(ctx, &graph.Edge{ID: "e", SourceID: "main", TargetID: "main", Type: graph.EdgeCalls}); err != nil {
		t.Fatal(err)
	}
	c, err = i.Candidates(ctx, view, []string{"auth"})
	if err != nil || c == nil || len(c.Names) != 2 {
		t.Fatalf("edge publication: %+v %v", c, err)
	}
	equalSearch(t, ctx, view, i, "auth")
}

func TestResetDropsPayloadAndUsesPersistentIndex(t *testing.T) {
	s, i := testIndex(t)
	ctx := context.Background()
	if err := s.AddNode(ctx, &graph.Node{ID: "n", Name: "Before", Type: graph.NodeFunction, DocComment: "large payload"}); err != nil {
		t.Fatal(err)
	}
	gen, _ := s.Generation(ctx)
	i.apply(embedded.NodeChange{Scope: s.WriteBranch(), Generation: gen, Reset: true})
	// A reset at the same generation must also invalidate; notifications may
	// be coalesced by a future consumer, and rebuilding must remain safe.
	if i.scopes[s.WriteBranch()].valid {
		t.Fatal("reset ignored")
	}
	if len(i.scopes[s.WriteBranch()].nodes) != 0 {
		t.Fatal("reset retained nodes")
	}
	equalSearch(t, ctx, s, i, "before")
	if i.scopes[s.WriteBranch()].valid {
		t.Fatal("request rebuilt the invalid scope")
	}
	if err := s.DeleteByBranch(s.WriteBranch()); err != nil {
		t.Fatal(err)
	}
	equalSearch(t, ctx, s, i, "before")
}
