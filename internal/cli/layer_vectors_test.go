package cli

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestDaemonLayerVectorsPendingBackgroundAndAdapter(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	ctx := context.Background()
	root := t.TempDir()
	repo, err := synthrepo.Generate(ctx, filepath.Join(root, "repo"), synthrepo.Options{Seed: 42, Files: 60, Packages: 3, Branches: 2, Worktrees: 2, DiffSizes: []int{5}})
	if err != nil {
		t.Fatal(err)
	}
	embedding.RegisterProvider("layer-vectors-offline", func(embedding.Config) (embedding.Provider, error) { return postingsEmbedder{}, nil })
	docs.RegisterProvider("layer-vectors-offline", func(docs.Config) (docs.Provider, error) { return nil, nil })
	cfg := &config.Config{ConfigDir: filepath.Join(root, "index"), Repositories: []config.RepositoryConfig{{Path: repo.Dir}}}
	cfg.Graph.DBPath = filepath.Join(cfg.ConfigDir, "graph.db")
	cfg.Docs.Provider = "layer-vectors-offline"
	cfg.Agents.EmbeddingProvider = "layer-vectors-offline"
	cfg.Watch.Exclude = []string{".git", "**/.git/**"}
	off := false
	cfg.Relations.Enabled = &off
	quiet := func(string, ...any) {}
	if err := RunSync(ctx, cfg, repoPaths(cfg), false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	owner, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	owner.vectors, err = openVectorStore(cfg, vectorGraphView(owner.graph), owner.graph.WriteBranch(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.vectors.Load(); err != nil {
		t.Fatal(err)
	}
	mainLen := owner.vectors.Len()
	branchCfg := *cfg
	branchCfg.Repositories = []config.RepositoryConfig{{Path: repo.Worktrees[1]}}
	ownerCtx := context.WithValue(ctx, daemonOwnerKey{}, owner)
	if err := RunSync(ownerCtx, &branchCfg, repoPaths(&branchCfg), false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"Query": "vector probe", "Limit": 200})
	request := daemon.Request{Operation: "vector_search", ViewRoot: repo.Dir, Branch: repo.Branches[1], Payload: payload}
	cold, err := owner.handle(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if cold.PendingEmbeddings == 0 {
		t.Fatal("cache misses not reported")
	}
	cfg.Vector.BackfillLimit = 1
	owner.maintenance.last = time.Now()
	work, _ := json.Marshal(backgroundWork{Root: repo.Worktrees[1], Scope: repo.Branches[1], Paths: []string{repo.Sources[0]}})
	pending := true
	for attempts := 0; attempts < 100; attempts++ {
		result, err := owner.runBackgroundCorpus(ctx, daemon.JobState{Background: work})
		if err != nil {
			t.Fatal(err)
		}
		pending = len(result.PendingIDs) > 0
		if !pending {
			break
		}
		if len(result.Continuation) == 0 || result.RetryAt.IsZero() {
			t.Fatal("missing durable continuation")
		}
	}
	if pending {
		t.Fatal("background did not catch up")
	}
	warm, err := owner.handle(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if warm.PendingEmbeddings != 0 {
		t.Fatalf("warm pending %d", warm.PendingEmbeddings)
	}
	var hits []search.Hit
	if err := json.Unmarshal(warm.Payload, &hits); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, hit := range hits {
		if hit.Node.Properties[graph.PropGraphSource] == repo.Branches[1] {
			found = true
		}
	}
	if !found {
		t.Fatal("adapter discarded warmed layer hits")
	}
	if owner.vectors.Len() != mainLen || owner.vectors.Dirty() {
		t.Fatal("branch background mutated main index")
	}
	request.Operation = "rag"
	if _, err := owner.handle(ctx, request); err != nil {
		t.Fatal(err)
	}
	var source string
	for _, path := range repo.Sources {
		if filepath.Ext(path) == ".go" {
			source = path
			break
		}
	}
	file, err := os.OpenFile(filepath.Join(repo.Worktrees[1], source), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("\nfunc DirtyVectorMarker() string { return \"dirty\" }\n"); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if err := RunSync(ownerCtx, &branchCfg, repoPaths(&branchCfg), false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	request.Operation = "vector_search"
	request.Branch = ""
	request.ViewRoot = repo.Worktrees[1]
	cold, err = owner.handle(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if cold.PendingEmbeddings == 0 {
		t.Fatal("dirty cache miss not reported")
	}
	for attempts := 0; attempts < 100; attempts++ {
		result, err := owner.runBackgroundCorpus(ctx, daemon.JobState{Background: work})
		if err != nil {
			t.Fatal(err)
		}
		pending = len(result.PendingIDs) > 0
		if !pending {
			break
		}
	}
	if pending {
		t.Fatal("dirty layer did not catch up")
	}
	warm, err = owner.handle(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if warm.PendingEmbeddings != 0 {
		t.Fatalf("dirty warm pending %d", warm.PendingEmbeddings)
	}
	if err := json.Unmarshal(warm.Payload, &hits); err != nil {
		t.Fatal(err)
	}
	found = false
	for _, hit := range hits {
		if hit.Node.Name == "DirtyVectorMarker" && strings.HasPrefix(hit.Node.Properties[graph.PropGraphSource], "@w/") {
			found = true
		}
	}
	if !found {
		t.Fatal("dirty vectors never reached the adapter")
	}
	if owner.vectors.Len() != mainLen || owner.vectors.Dirty() {
		t.Fatal("dirty background mutated main")
	}
}
