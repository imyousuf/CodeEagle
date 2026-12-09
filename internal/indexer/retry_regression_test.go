package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/internal/watcher"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type retryParser struct {
	parser.Parser
	fail     bool
	attempts []string
}

func (p *retryParser) ParseFile(path string, content []byte) (*parser.ParseResult, error) {
	p.attempts = append(p.attempts, path)
	if p.fail && path == "bad.go" {
		return nil, errors.New("injected per-file failure")
	}
	return p.Parser.ParseFile(path, content)
}
func retryIndexer(root string, s graph.Store, p *retryParser) *Indexer {
	reg := parser.NewRegistry()
	reg.Register(p)
	return NewIndexer(IndexerConfig{GraphStore: s, ParserRegistry: reg, RepoRoots: []string{root}, WatcherConfig: &watcher.WatcherConfig{Paths: []string{root}, ExcludePatterns: []string{".git", "**/.git/**"}}, Logger: func(string, ...any) {}})
}
func retryGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}
func retryWrite(t *testing.T, dir, path, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}
func retryStatePaths(t *testing.T, bs *BranchSyncState) []string {
	t.Helper()
	data, err := json.Marshal(bs)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		RetryPaths []string `json:"retry_paths"`
	}
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s.RetryPaths
}
func retryFixture(t *testing.T) (string, *embedded.BranchStore, *retryParser) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	r, err := synthrepo.Generate(context.Background(), t.TempDir(), synthrepo.Options{Files: 12, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	retryWrite(t, r.Dir, "bad.go", "package p\nfunc Bad() {}\n")
	retryWrite(t, r.Dir, "good.go", "package p\nfunc Good() {}\n")
	retryGit(t, r.Dir, "add", "-A")
	retryGit(t, r.Dir, "commit", "-qm", "retry fixture")
	s, err := embedded.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return r.Dir, s, &retryParser{Parser: golang.NewParser()}
}

func TestFullFailureAdvancesCommitAndRetriesOnlyFailedPath(t *testing.T) {
	root, s, p := retryFixture(t)
	ctx := context.Background()
	p.fail = true
	state := &SyncState{}
	idx := retryIndexer(root, s, p)
	if err := syncGitRepo(ctx, idx, root, state, false, "main"); err != nil {
		t.Fatalf("per-file failure aborted full sync: %v", err)
	}
	head, err := gitutil.GetCurrentHEAD(root)
	if err != nil {
		t.Fatal(err)
	}
	bs := state.GetBranchState("main")
	if bs.LastCommit != head {
		t.Fatal("full failure blocked commit")
	}
	if got := retryStatePaths(t, bs); !reflect.DeepEqual(got, []string{"bad.go"}) {
		t.Fatalf("retry paths %v", got)
	}
	if len(idx.Stats().Errors) != 1 {
		t.Fatalf("errors %v", idx.Stats().Errors)
	}
	path := filepath.Join(t.TempDir(), "sync.state")
	if err := state.Save(path); err != nil {
		t.Fatal(err)
	}
	state, err = LoadSyncState(path)
	if err != nil {
		t.Fatal(err)
	}
	// No content or HEAD change: only persisted retry state can find this file.
	p.fail = false
	p.attempts = nil
	if err := syncGitRepo(ctx, retryIndexer(root, s, p), root, state, false, "main"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.attempts, []string{"bad.go"}) {
		t.Fatalf("next sync was not a targeted retry: %v", p.attempts)
	}
	if got := retryStatePaths(t, state.GetBranchState("main")); len(got) != 0 {
		t.Fatalf("successful retry retained %v", got)
	}
}

func TestDiffFailureAdvancesAndClearsAfterRecovery(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(map[bool]string{false: "fixed", true: "deleted"}[deleted], func(t *testing.T) {
			root, s, p := retryFixture(t)
			ctx := context.Background()
			state := &SyncState{}
			if err := syncGitRepo(ctx, retryIndexer(root, s, p), root, state, false, "main"); err != nil {
				t.Fatal(err)
			}
			retryWrite(t, root, "bad.go", "package p\nfunc ChangedBad() {}\n")
			retryWrite(t, root, "good.go", "package p\nfunc ChangedGood() {}\n")
			retryGit(t, root, "add", "-A")
			retryGit(t, root, "commit", "-qm", "changed files")
			p.fail = true
			p.attempts = nil
			idx := retryIndexer(root, s, p)
			if err := syncGitRepo(ctx, idx, root, state, false, "main"); err != nil {
				t.Fatalf("per-file diff failure aborted: %v", err)
			}
			head, _ := gitutil.GetCurrentHEAD(root)
			bs := state.GetBranchState("main")
			if bs.LastCommit != head || !reflect.DeepEqual(retryStatePaths(t, bs), []string{"bad.go"}) {
				t.Fatalf("state %+v", bs)
			}
			if len(idx.Stats().Errors) != 1 {
				t.Fatalf("errors %v", idx.Stats().Errors)
			}
			p.attempts = nil
			if deleted {
				if err := os.Remove(filepath.Join(root, "bad.go")); err != nil {
					t.Fatal(err)
				}
			} else {
				p.fail = false
			}
			retryWrite(t, root, "good.go", "package p\nfunc DirtyGood() {}\n")
			if err := syncGitRepo(ctx, retryIndexer(root, s, p), root, state, false, "main"); err != nil {
				t.Fatal(err)
			}
			if len(retryStatePaths(t, bs)) != 0 {
				t.Fatalf("retry not cleared: %+v", bs)
			}
			if !deleted && (len(p.attempts) < 1 || p.attempts[0] != "bad.go") {
				t.Fatalf("retry was not first: %v", p.attempts)
			}
			if !reflect.DeepEqual(bs.WorkingTreePaths, []string{"good.go"}) && !deleted {
				t.Fatalf("working paths %+v", bs.WorkingTreePaths)
			}
			if deleted {
				ns, err := s.QueryNodes(ctx, graph.NodeFilter{FilePath: "bad.go"})
				if err != nil || len(ns) != 0 {
					t.Fatalf("deleted retry nodes %v %v", ns, err)
				}
			}
		})
	}
}

func TestDirtyCheckoutsUseCommittedScopeAndIncrementalPaths(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	ctx := context.Background()
	r, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 24, History: 1, Branches: 2, Worktrees: 3, Detached: 1, DiffSizes: []int{0}})
	if err != nil {
		t.Fatal(err)
	}
	for i, root := range r.Worktrees {
		t.Run([]string{"main", "attached", "detached"}[i], func(t *testing.T) {
			db, dir := t.TempDir(), t.TempDir()
			p := &retryParser{Parser: golang.NewParser()}
			id, err := gitutil.ResolveIdentity(root)
			if err != nil {
				t.Fatal(err)
			}
			sync := func() {
				scope, reads, err := gitutil.ResolveReadBranches([]string{root})
				if err != nil {
					t.Fatal(err)
				}
				if scope != id.CommittedScope() {
					t.Errorf("dirty write scope %q expected %q", scope, id.CommittedScope())
				}
				s, err := embedded.NewBranchStore(db, scope, reads)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if err := SyncFiles(ctx, retryIndexer(root, s, p), []string{root}, dir, false, scope); err != nil {
					t.Fatal(err)
				}
				branches, err := s.ListBranches()
				if err != nil {
					t.Fatal(err)
				}
				for _, b := range branches {
					if strings.HasPrefix(b, "@w/") {
						t.Fatalf("dirty scope created: %v", branches)
					}
				}
			}
			sync()
			var rel string
			for _, path := range r.Sources {
				if strings.HasSuffix(path, ".go") {
					rel = path
					break
				}
			}
			original, err := os.ReadFile(filepath.Join(root, rel))
			if err != nil {
				t.Fatal(err)
			}
			retryWrite(t, root, rel, string(original)+"\n// dirty save\n")
			p.attempts = nil
			sync()
			if !reflect.DeepEqual(p.attempts, []string{rel}) {
				t.Fatalf("dirty save reindexed %v, expected %s", p.attempts, rel)
			}
			retryWrite(t, root, rel, string(original))
			p.attempts = nil
			sync()
			if !reflect.DeepEqual(p.attempts, []string{rel}) {
				t.Fatalf("restoring clean HEAD did not replay WorkingTreePaths: %v", p.attempts)
			}
			p.attempts = nil
			sync()
			if len(p.attempts) != 0 {
				t.Fatalf("clean subsequent sync reparsed %v", p.attempts)
			}
		})
	}
}

type retryDeleteStore struct {
	graph.Store
	fail bool
}

func (s *retryDeleteStore) DeleteByFile(ctx context.Context, path string) error {
	if s.fail && path == "bad.go" {
		return errors.New("injected delete failure")
	}
	return s.Store.DeleteByFile(ctx, path)
}
func TestDeletionFailureIsRetriedWithoutBlockingCommit(t *testing.T) {
	root, base, p := retryFixture(t)
	s := &retryDeleteStore{Store: base}
	ctx := context.Background()
	state := &SyncState{}
	if err := syncGitRepo(ctx, retryIndexer(root, s, p), root, state, false, "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "bad.go")); err != nil {
		t.Fatal(err)
	}
	retryGit(t, root, "add", "-A")
	retryGit(t, root, "commit", "-qm", "delete bad file")
	s.fail = true
	idx := retryIndexer(root, s, p)
	if err := syncGitRepo(ctx, idx, root, state, false, "main"); err != nil {
		t.Fatalf("per-file delete failure aborted: %v", err)
	}
	bs := state.GetBranchState("main")
	head, _ := gitutil.GetCurrentHEAD(root)
	if bs.LastCommit != head || !reflect.DeepEqual(retryStatePaths(t, bs), []string{"bad.go"}) {
		t.Fatalf("delete progress %+v", bs)
	}
	if len(idx.Stats().Errors) != 1 {
		t.Fatalf("errors %v", idx.Stats().Errors)
	}
	s.fail = false
	p.attempts = nil
	if err := syncGitRepo(ctx, retryIndexer(root, s, p), root, state, false, "main"); err != nil {
		t.Fatal(err)
	}
	if len(retryStatePaths(t, bs)) != 0 || len(p.attempts) != 0 {
		t.Fatalf("delete retry progress %+v attempts %v", bs, p.attempts)
	}
	ns, err := base.QueryNodes(ctx, graph.NodeFilter{FilePath: "bad.go"})
	if err != nil || len(ns) != 0 {
		t.Fatalf("stale deleted nodes %v %v", ns, err)
	}
}

func TestRepositoryCancellationDoesNotAdvanceCommit(t *testing.T) {
	root, s, p := retryFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	state := &SyncState{}
	err := syncGitRepo(ctx, retryIndexer(root, s, p), root, state, false, "main")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation %v", err)
	}
	if state.GetBranchState("main").LastCommit != "" {
		t.Fatal("canceled repository sync advanced commit")
	}
}
