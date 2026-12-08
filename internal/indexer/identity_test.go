package indexer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func identityIndexer(t *testing.T, root string, store graph.Store) *Indexer {
	t.Helper()
	reg := parser.NewRegistry()
	reg.Register(golang.NewParser())
	return NewIndexer(IndexerConfig{GraphStore: store, ParserRegistry: reg, RepoRoots: []string{root}, Logger: func(string, ...any) {}})
}

func TestFailedFileDoesNotAdvanceCommit(t *testing.T) {
	ctx := context.Background()
	repo, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	store, err := embedded.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	state := &SyncState{}
	path := filepath.Join(repo.Dir, "bad.go")
	if err := os.WriteFile(path, []byte("package broken\nfunc ("), 0600); err != nil {
		t.Fatal(err)
	}
	if err := syncGitRepo(ctx, identityIndexer(t, repo.Dir, store), repo.Dir, state, false, "main"); err == nil {
		t.Fatal("failed parse reported success")
	}
	if state.GetBranchState("main").LastCommit != "" {
		t.Fatal("advanced past failed initial index")
	}
	if err := os.WriteFile(path, []byte("package fixed\nfunc Fixed() {}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := syncGitRepo(ctx, identityIndexer(t, repo.Dir, store), repo.Dir, state, false, "main"); err != nil {
		t.Fatal(err)
	}
	old := state.GetBranchState("main").LastCommit
	if err := os.WriteFile(path, []byte("package broken\nfunc ("), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "-A"}, {"-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "broken"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo.Dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	if err := syncGitRepo(ctx, identityIndexer(t, repo.Dir, store), repo.Dir, state, false, "main"); err == nil {
		t.Fatal("failed incremental parse reported success")
	}
	if state.GetBranchState("main").LastCommit != old {
		t.Fatal("advanced past failed incremental index")
	}
}

func TestWorktreeRecordedPathMatchesMainInMultiRepo(t *testing.T) {
	repo, err := synthrepo.Generate(context.Background(), t.TempDir(), synthrepo.Options{Files: 12, History: 1, Worktrees: 2, Detached: 1})
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	main := NewIndexer(IndexerConfig{RepoRoots: []string{repo.Dir, other}})
	wt := NewIndexer(IndexerConfig{RepoRoots: []string{repo.Worktrees[1], other}})
	if !IsGitRepo(repo.Worktrees[1]) {
		t.Fatal("gitfile worktree rejected")
	}
	path := "packages/p000/entry.go"
	if a, b := main.toRelativePath(filepath.Join(repo.Dir, path)), wt.toRelativePath(filepath.Join(repo.Worktrees[1], path)); a != b {
		t.Fatalf("main=%s worktree=%s", a, b)
	}
}

func TestDetachedCleanupRegistry(t *testing.T) {
	ctx := context.Background()
	repo, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1, Worktrees: 2, Detached: 1})
	if err != nil {
		t.Fatal(err)
	}
	id, err := gitutil.ResolveIdentity(repo.Worktrees[1])
	if err != nil {
		t.Fatal(err)
	}
	scope := id.CommittedScope()
	store, err := embedded.NewBranchStore(t.TempDir(), scope, []string{scope})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.AddNode(ctx, &graph.Node{ID: "kept", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	state := &SyncState{ScopeRegistryReady: true}
	state.GetBranchState(scope).RepositoryID = id.RepositoryID
	if err := CleanupStaleBranches(ctx, store, repo.Dir, state, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetNode(ctx, "kept"); err != nil {
		t.Fatal("deleted live detached scope")
	}
	cmd := exec.Command("git", "worktree", "remove", repo.Worktrees[1])
	cmd.Dir = repo.Dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("remove fixture worktree: %v %s", err, out)
	}
	if err := CleanupStaleBranches(ctx, store, repo.Dir, state, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetNode(ctx, "kept"); err == nil {
		t.Fatal("dead detached scope survived")
	}
}

type noStatsStore struct{ graph.Store }

func (noStatsStore) Stats(context.Context) (*graph.GraphStats, error) { panic("hot path graph scan") }
func TestStatsDoesNotScanGraph(t *testing.T) {
	idx := NewIndexer(IndexerConfig{GraphStore: noStatsStore{}})
	if s := idx.Stats(); s.NodesTotal != -1 || s.EdgesTotal != -1 {
		t.Fatalf("unknown totals must be explicit: %+v", s)
	}
}
