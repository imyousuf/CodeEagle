package e2e_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/generic"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestSmokeDefaultsAndSharedDirectories(t *testing.T) {
	ctx := context.Background()
	for _, def := range []string{"main", "develop", "feature"} {
		t.Run(def, func(t *testing.T) {
			r, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1, DefaultBranch: def, NonCodeFiles: 2})
			if err != nil {
				t.Fatal(err)
			}
			root, err := r.CloneBranch(ctx, "clone", def)
			if err != nil {
				t.Fatal(err)
			}
			g, err := embedded.NewBranchStore(t.TempDir(), def, []string{def})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			reg := parser.NewRegistry()
			reg.Register(golang.NewParser())
			reg.SetFallback(generic.NewGenericParser(nil, nil, nil, 0))
			state := t.TempDir()
			sync := func() {
				t.Helper()
				idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: g, LayerStore: g, ParserRegistry: reg, RepoRoots: []string{root}})
				if err := indexer.SyncFiles(ctx, idx, []string{root}, state, false, def); err != nil {
					t.Fatal(err)
				}
			}
			check := func(view *embedded.BranchStore, want bool) {
				t.Helper()
				ns, err := view.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeDirectory, FilePath: "documents/shared"})
				if err != nil || (len(ns) == 1) != want {
					t.Fatalf("directory visible=%v want=%v err=%v", len(ns), want, err)
				}
				es, err := view.GetEdges(ctx, graph.NewNodeID(string(graph.NodeDirectory), "documents", "documents"), graph.EdgeContains)
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, e := range es {
					if e.TargetID == graph.NewNodeID(string(graph.NodeDirectory), "documents/shared", "shared") {
						found = true
					}
				}
				if found != want {
					t.Fatalf("shared hierarchy edge visible=%v want=%v", found, want)
				}
			}
			sync()
			check(g, true)
			git(t, root, "checkout", "-qb", "branch")
			for _, path := range []string{"documents/shared/note000.txt", "documents/shared/note001.txt"} {
				write(t, root, path, "Edited shared document.\n")
			}
			sync() // two dirty artifacts emit the same Directory IDs
			git(t, root, "add", "-A")
			git(t, root, "commit", "-qm", "edit shared contributors")
			sync() // the same shape in the committed layer
			if err := os.Remove(filepath.Join(root, "documents/shared/note000.txt")); err != nil {
				t.Fatal(err)
			}
			git(t, root, "add", "-A")
			git(t, root, "commit", "-qm", "remove one contributor")
			sync()
			id, err := gitutil.ResolveIdentity(root)
			if err != nil {
				t.Fatal(err)
			}
			view := g.View("branch", []string{id.DirtyScope(), "branch", def})
			check(view, true)
			check(g, true)
			if err := os.Remove(filepath.Join(root, "documents/shared/note001.txt")); err != nil {
				t.Fatal(err)
			}
			sync()
			check(view, false)
			check(g, true)
			git(t, root, "checkout", "--", "documents/shared/note001.txt")
			git(t, root, "checkout", def)
			for _, path := range []string{"documents/shared/note000.txt", "documents/shared/note001.txt"} {
				if err := os.Remove(filepath.Join(root, path)); err != nil {
					t.Fatal(err)
				}
				git(t, root, "add", "-A")
				git(t, root, "commit", "-qm", "remove main contributor")
				sync()
				check(g, strings.Contains(path, "000"))
			}
		})
	}
}

func TestCloneWithOnlyRemoteDefault(t *testing.T) {
	ctx := context.Background()
	r, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1, DefaultBranch: "develop", Branches: 2, DiffSizes: []int{0}})
	if err != nil {
		t.Fatal(err)
	}
	root, err := r.CloneBranch(ctx, "clone", r.Branches[1])
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{repo: r, db: t.TempDir(), state: t.TempDir()}
	f.sync(t, root)
	_, reads, err := gitutil.ResolveReadBranches([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(reads) != 2 || reads[1] != "develop" {
		t.Fatalf("reads: %v", reads)
	}
}
