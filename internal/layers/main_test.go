package layers_test

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"os"
	"path/filepath"
	"testing"
)

func TestMainBuildUsesCommittedBytesAndCache(t *testing.T) {
	ctx := context.Background()
	repo, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 15, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	g, err := embedded.NewBranchStore(filepath.Join(t.TempDir(), "db"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	p := &countingParser{}
	b := layers.Builder{Cache: g.LayerStorage().Cache(), RepositoryID: "repo", Select: func(string) (parser.Parser, string, string) { return p, "test/v1", "config" }}
	file := repo.Sources[0]
	original, err := os.ReadFile(filepath.Join(repo.Dir, file))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Dir, file), []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := b.Main(ctx, repo.Dir, "main", repo.MainCommit)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := layers.BuildIndex(ctx, b.Cache, m)
	if err != nil {
		t.Fatal(err)
	}
	if n := idx.Node(file); n == nil || n.DocComment != string(original) {
		t.Fatalf("committed bytes missing: %+v", n)
	}
	calls := p.calls.Load()
	if _, err := b.Main(ctx, repo.Dir, "main", repo.MainCommit); err != nil {
		t.Fatal(err)
	}
	if p.calls.Load() != calls {
		t.Fatal("warm main build reparsed blobs")
	}
}
