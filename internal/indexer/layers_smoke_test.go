package indexer

import (
	"context"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
)

func TestMainBuildErrorReachesCaller(t *testing.T) {
	ctx := context.Background()
	r, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	idx := NewIndexer(IndexerConfig{GraphStore: g, LayerStore: g, ParserRegistry: registry, RepoRoots: []string{r.Dir}, LayerConfigHash: "invalid\x00hash"})
	err = SyncFiles(ctx, idx, []string{r.Dir}, t.TempDir(), false, "main")
	if err == nil || !strings.Contains(err.Error(), "parse cache key components") {
		t.Fatalf("lost build error: %v", err)
	}
}
