package cli

import (
	"context"
	"encoding/json"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFreshIndexesLatestWorktreeSave(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	root := t.TempDir()
	repo, err := synthrepo.Generate(ctx, filepath.Join(root, "repo"), synthrepo.Options{Files: 12, Packages: 3, History: 1, Worktrees: 2, Detached: 1})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: filepath.Join(root, "config"), Graph: config.GraphConfig{DBPath: filepath.Join(root, "db")}, Repositories: []config.RepositoryConfig{{Path: repo.Dir}}, Languages: []string{"go"}}
	if err := os.Mkdir(cfg.ConfigDir, 0700); err != nil {
		t.Fatal(err)
	}
	o, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	if err := o.serve(ctx); err != nil {
		t.Fatal(err)
	}
	view := repo.Worktrees[1]
	if err := os.WriteFile(filepath.Join(view, "fresh.go"), []byte("package fresh\nfunc LatestSavedSymbol() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(view, "broken.go")
	if err := os.WriteFile(badPath, []byte("package fresh\nfunc Broken( {"), 0600); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(daemon.WireFilter{NamePattern: "LatestSavedSymbol"})
	client, err := daemon.Discover(cfg.Graph.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Call(ctx, daemon.Request{Operation: "query", ViewRoot: view, Fresh: true, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	var nodes []*graph.Node
	if err := json.Unmarshal(response.Payload, &nodes); err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || response.Generation == 0 || response.Revision == 0 || response.CompletedRevision < response.Revision {
		t.Fatalf("fresh result: %+v nodes=%d", response, len(nodes))
	}
	if response.FileErrorCount != 1 || len(response.FileErrors) != 1 || response.FileErrors[0].Path != badPath {
		t.Fatalf("per-file failure not reported: %+v", response)
	}
	if err := os.WriteFile(badPath, []byte("package fresh\nfunc Repaired() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	repaired, err := client.Call(ctx, daemon.Request{Operation: "query", ViewRoot: view, Fresh: true, Payload: payload})
	if err != nil || repaired.FileErrorCount != 0 {
		t.Fatalf("retry did not recover: %+v %v", repaired, err)
	}
	if _, err := client.Call(ctx, daemon.Request{Operation: "wait", ViewRoot: view, Revision: response.Revision}); err != nil {
		t.Fatal(err)
	}
	main, err := client.Call(ctx, daemon.Request{Operation: "query", ViewRoot: repo.Dir, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(main.Payload, &nodes); err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 0 {
		t.Fatal("worktree save leaked into main")
	}
}
