package embedded

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestSnapshotKeepsPublicationGeneration(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	put := func(name string) {
		t.Helper()
		if err := s.ReplaceFile(ctx, "a.go", []*graph.Node{{ID: "a", Name: name, Type: graph.NodeFunction, FilePath: "a.go"}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	put("before")
	err = s.Snapshot(ctx, func(snapshot context.Context) error {
		first, err := s.Generation(snapshot)
		if err != nil {
			return err
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			err := s.ReplaceFile(ctx, "a.go", []*graph.Node{{ID: "a", Name: "after", Type: graph.NodeFunction, FilePath: "a.go"}}, nil)
			if err != nil {
				t.Error(err)
			}
		}()
		<-done
		n, err := s.GetNode(snapshot, "a")
		if err != nil {
			return err
		}
		if n.Name != "before" {
			t.Errorf("snapshot changed: %s", n.Name)
		}
		nodes, err := s.QueryNodes(snapshot, graph.NodeFilter{FilePath: "a.go"})
		if err != nil {
			return err
		}
		if len(nodes) != 1 || nodes[0].Name != "before" {
			t.Error("index scan escaped snapshot")
		}
		after, err := s.Generation(snapshot)
		if after != first {
			t.Errorf("generation changed: %d -> %d", first, after)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.Generation(ctx)
	if err != nil || g != 2 {
		t.Fatalf("generation: %d %v", g, err)
	}
	if err := s.DeleteByFile(ctx, "a.go"); err != nil {
		t.Fatal(err)
	}
	g, err = s.Generation(ctx)
	if err != nil || g != 3 {
		t.Fatalf("deletion generation: %d %v", g, err)
	}
}

func TestGenerationRollbackAndReopen(t *testing.T) {
	path := t.TempDir()
	ctx := context.Background()
	s, err := NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	edge := &graph.Edge{ID: "call", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls, Properties: map[string]string{"linker_lane": "calls"}}
	if err := s.ReplaceLinkedEdges(ctx, "a.go", []*graph.Edge{edge}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceLinkedEdges(ctx, "a.go", []*graph.Edge{nil}); err == nil {
		t.Fatal("invalid replacement succeeded")
	}
	if g, err := s.Generation(ctx); err != nil || g != 1 {
		t.Fatalf("failed write advanced generation: %d %v", g, err)
	}
	if err := s.ReplaceLinkedEdges(ctx, "a.go", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if g, err := reopened.Generation(ctx); err != nil || g != 2 {
		t.Fatalf("persisted generation: %d %v", g, err)
	}
}
