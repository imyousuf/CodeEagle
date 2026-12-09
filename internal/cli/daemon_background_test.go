package cli

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type pathCountingStore struct {
	graph.Store
	paths map[string]int
	scans int
}

func (s *pathCountingStore) QueryNodes(ctx context.Context, filter graph.NodeFilter) ([]*graph.Node, error) {
	if filter.FilePath == "" {
		s.scans++
	} else {
		s.paths[filter.FilePath]++
	}
	return s.Store.QueryNodes(ctx, filter)
}

func TestBackgroundVectorsOnlyReconcilePendingPaths(t *testing.T) {
	dir := t.TempDir()
	g, err := embedded.NewBranchStore(filepath.Join(dir, "graph"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	ctx := context.Background()
	counting := &pathCountingStore{Store: g, paths: map[string]int{}}
	e := &recordingVectorEmbedder{bagOfWordsEmbedder: bagOfWordsEmbedder{model: "bow-64"}}
	vs, err := vectorstore.New(counting, e, "main", filepath.Join(dir, "vec.idx"), filepath.Join(dir, "vec.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer vs.Close()
	cfg := &config.Config{}
	cfg.Vector.BackfillLimit = 1
	if _, err := syncBackgroundVectors(ctx, vs, cfg, counting, backgroundWork{Full: true}); err != nil {
		t.Fatal(err)
	}
	counting.scans = 0
	for _, path := range []string{"a.go", "b.go", "unrelated.go"} {
		if err := g.AddNode(ctx, &graph.Node{ID: path, Type: graph.NodeFunction, Name: path, FilePath: path, Signature: "func Hello()"}); err != nil {
			t.Fatal(err)
		}
	}
	work := backgroundWork{Paths: []string{"a.go", "b.go", "a.go"}}
	pending, err := syncBackgroundVectors(ctx, vs, cfg, counting, work)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || vs.Len() != 1 {
		t.Fatalf("budget: pending %v vectors %d", pending, vs.Len())
	}
	pending, err = syncBackgroundVectors(ctx, vs, cfg, counting, work)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 || vs.Len() != 2 {
		t.Fatalf("resume: pending %v vectors %d", pending, vs.Len())
	}
	if counting.scans != 0 || counting.paths["a.go"] != 2 || counting.paths["b.go"] != 2 || counting.paths["unrelated.go"] != 0 {
		t.Fatalf("queried outside accumulated paths: %+v", counting)
	}
	if _, exists := vs.Vector("unrelated.go"); exists {
		t.Fatal("embedded unrelated file")
	}
	if _, err := syncBackgroundVectors(ctx, vs, cfg, counting, backgroundWork{Full: true}); err != nil {
		t.Fatal(err)
	}
	if vs.Len() != 3 || counting.scans == 0 {
		t.Fatal("explicit Full job did not backfill")
	}
}
