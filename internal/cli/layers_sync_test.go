package cli

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLayerSyncBuildsMainPackageCards(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo, err := synthrepo.Generate(ctx, filepath.Join(root, "repo"), synthrepo.Options{Files: 60, Packages: 3})
	if err != nil {
		t.Fatal(err)
	}
	embedding.RegisterProvider("layer-cards", func(embedding.Config) (embedding.Provider, error) { return postingsEmbedder{}, nil })
	docs.RegisterProvider("layer-cards", func(docs.Config) (docs.Provider, error) { return nil, nil })
	cfg := &config.Config{ConfigDir: filepath.Join(root, "index"), Repositories: []config.RepositoryConfig{{Path: repo.Dir}}}
	cfg.Graph.DBPath = filepath.Join(cfg.ConfigDir, "graph.db")
	cfg.Docs.Provider = "layer-cards"
	cfg.Agents.EmbeddingProvider = "layer-cards"
	cfg.Watch.Exclude = []string{".git", "**/.git/**"}
	off := false
	cfg.Relations.Enabled = &off
	quiet := func(string, ...any) {}
	readme := filepath.Join(repo.Dir, filepath.Dir(repo.Sources[0]), "README.md")
	if err := os.WriteFile(readme, []byte("# Package\n\nUNCOMMITTED_README_SENTINEL\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Exercise the production summary-capture path, not a direct indexer call.
	// A legacy batch callback silently switched this path back to PrepareMain.
	t.Setenv("CODEEAGLE_TIMINGS", "1")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = oldStderr }()
	output := make(chan string, 1)
	go func() { data, _ := io.ReadAll(r); output <- string(data) }()
	syncErr := RunSync(ctx, cfg, repoPaths(cfg), false, false, quiet, quiet)
	os.Stderr = oldStderr
	_ = w.Close()
	lines := <-output
	_ = r.Close()
	if syncErr != nil {
		t.Fatal(syncErr)
	}
	if !strings.Contains(lines, "main prepare streaming=true") || strings.Contains(lines, "streaming=false") {
		t.Fatalf("CLI sync did not stream preparation: %s", lines)
	}
	for _, phase := range []string{"journal", "replay", "cleanup"} {
		if !strings.Contains(lines, "main "+phase+" ") {
			t.Fatalf("missing %s timing: %s", phase, lines)
		}
	}
	if err := ctx.Err(); err != nil {
		t.Fatal(err)
	}
	s, err := embedded.NewBranchStore(cfg.Graph.DBPath, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ns, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodePackage})
	if err != nil {
		t.Fatal(err)
	}
	if len(ns) == 0 {
		t.Fatal("no package nodes")
	}
	for _, n := range ns {
		if strings.Contains(n.Properties["package_card"], "UNCOMMITTED_README_SENTINEL") {
			t.Errorf("main card includes dirty README: %s", n.FilePath)
		}
		if n.Properties["package_card"] == "" && n.Properties["summary_owner"] == "" {
			t.Errorf("package lacks card: %+v", n)
		}
	}
}
