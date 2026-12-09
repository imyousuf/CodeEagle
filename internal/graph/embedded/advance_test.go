package embedded

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestMainBatchInterruptedChunksResumeAfterReopen(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	s, err := NewBranchStore(root, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	run, cancel := context.WithCancel(ctx)
	before, err := s.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stop := s.OnCommitted(func(NodeChange) { cancel() })
	batch := MainBatch{ChunkOperations: 1, Files: []FileReplacement{{Path: "a.go", Nodes: []*graph.Node{{ID: "a", Name: "A", FilePath: "a.go", Type: graph.NodeFunction}}}, {Path: "b.go", Nodes: []*graph.Node{{ID: "b", Name: "B", FilePath: "b.go", Type: graph.NodeFunction}}}}}
	if err := s.PublishMain(run, batch); err == nil {
		t.Fatal("interruption ignored")
	}
	stop()
	cancel()
	p, err := s.Publishing(ctx)
	if err != nil || p == nil || p.Preparing || p.Next != 1 {
		t.Fatalf("publishing marker %+v %v", p, err)
	}
	if gen, err := s.Generation(ctx); err != nil || gen != before {
		t.Fatalf("partial publication generation = %d, want %d: %v", gen, before, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewBranchStore(root, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.ResumeMain(ctx); err != nil {
		t.Fatal(err)
	}
	if p, err := s.Publishing(ctx); err != nil || p != nil {
		t.Fatalf("unfinished publication %+v %v", p, err)
	}
	if gen, err := s.Generation(ctx); err != nil || gen != before+1 {
		t.Fatalf("resumed publication generation = %d, want %d: %v", gen, before+1, err)
	}
	for _, id := range []string{"a", "b"} {
		if _, err := s.GetNode(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ResumeMain(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestMainBatchPublishesNodesAndLinksTogether(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	node := func(id, path string) *graph.Node {
		return &graph.Node{ID: id, Name: id, Type: graph.NodeFunction, FilePath: path}
	}
	if err := s.ReplaceFile(ctx, "a.go", []*graph.Node{node("a", "a.go")}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceFile(ctx, "b.go", []*graph.Node{node("old", "b.go")}, nil); err != nil {
		t.Fatal(err)
	}
	edge := func(target string) *graph.Edge {
		return &graph.Edge{ID: "call-" + target, Type: graph.EdgeCalls, SourceID: "a", TargetID: target, Properties: map[string]string{"owner_path": "a.go", "linker_lane": "foreground"}}
	}
	if err := s.ReplaceLinkedEdges(ctx, "a.go", []*graph.Edge{edge("old")}); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(ctx, func(old context.Context) error {
		before, _ := s.Generation(old)
		batch := MainBatch{Files: []FileReplacement{{Path: "b.go", Nodes: []*graph.Node{node("new", "b.go")}}}, Linked: map[string][]*graph.Edge{"a.go": {edge("new")}}}
		if err := s.PublishMain(ctx, batch); err != nil {
			return err
		}
		after, _ := s.Generation(ctx)
		if after != before+1 {
			t.Fatalf("generation %d->%d", before, after)
		}
		for _, tc := range []struct {
			ctx  context.Context
			want string
		}{{old, "old"}, {ctx, "new"}} {
			es, err := s.GetEdges(tc.ctx, "a", graph.EdgeCalls)
			if err != nil || len(es) != 1 || es[0].TargetID != tc.want {
				t.Fatalf("mixed publication: %+v %v", es, err)
			}
			if _, err := s.GetNode(tc.ctx, tc.want); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
