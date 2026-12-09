package e2e_test

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/python"
	"github.com/imyousuf/CodeEagle/internal/parser/typescript"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// recordsPerTxn matches the limited store used by the first-sync tests.
// One more source file than this cannot fit in a single manifest transaction.
func recordsPerTxn(t *testing.T) int {
	t.Helper()
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil).WithMemTableSize(1 << 20).WithValueThreshold(16 << 10))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(layers.File{Deleted: true}); err != nil {
		t.Fatal(err)
	}
	val := append([]byte(nil), buf.Bytes()...)
	txn := db.NewTransaction(true)
	defer txn.Discard()
	n := 0
	for {
		err := txn.Set([]byte(fmt.Sprintf("m\x00feature\x00p/%06d.go", n)), val)
		if errors.Is(err, badger.ErrTxnTooBig) {
			if n < 2 {
				t.Fatalf("probe fit %d records", n)
			}
			return n
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
}

func limitedSync(t *testing.T, db, state, dir string, before func(context.Context, *embedded.BranchStore, embedded.MainBatch) error) {
	t.Helper()
	branch, reads := gitutil.BuildReadBranches([]string{dir})
	s, err := embedded.OpenLimitedStore(db, branch, reads)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var hook func(context.Context, embedded.MainBatch) error
	if before != nil {
		hook = func(ctx context.Context, batch embedded.MainBatch) error {
			return before(ctx, s, batch)
		}
	}
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	registry.Register(python.NewParser())
	registry.Register(typescript.NewParser())
	idx := indexer.NewIndexer(indexer.IndexerConfig{
		GraphStore:        s,
		LayerStore:        s,
		ParserRegistry:    registry,
		RepoRoots:         []string{dir},
		Logger:            func(string, ...any) {},
		BeforeMainPublish: hook,
	})
	if err := indexer.SyncFiles(context.Background(), idx, []string{dir}, state, false, branch); err != nil {
		t.Fatal(err)
	}
	if stats := idx.Stats(); len(stats.Errors) > 0 {
		t.Fatalf("parse errors: %v", stats.Errors)
	}
}

func TestOversizedFirstSyncCleanRoot(t *testing.T) {
	limit := recordsPerTxn(t)
	n := limit + 1
	t.Logf("source files %d", n)
	r, err := synthrepo.Generate(context.Background(), t.TempDir(), synthrepo.Options{Files: n + 6, Packages: 3, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	if status := git(t, r.Dir, "status", "--porcelain"); status != "" {
		t.Fatalf("checkout not clean: %s", status)
	}
	db, state := t.TempDir(), t.TempDir()
	limitedSync(t, db, state, r.Dir, nil)
	assertOversizedMain(t, db, r.Dir, limit)
}

func TestOversizedFirstSyncWithDirtyLayerBeforeMain(t *testing.T) {
	ctx := context.Background()
	limit := recordsPerTxn(t)
	n := limit + 1
	r, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: n + 6, Packages: 3, History: 1, Branches: 2, Worktrees: 2, DiffSizes: []int{0}})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Worktrees) != 2 {
		t.Fatalf("worktrees: %v", r.Worktrees)
	}
	id, err := gitutil.ResolveIdentity(r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	db, state := t.TempDir(), t.TempDir()
	// ParentScope stays empty: main's key does not exist yet, and an empty
	// parent is still in the pin set for the root checkout's dirty layer.
	g, err := embedded.OpenLimitedStore(db, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	pre := layers.Manifest{Metadata: layers.Metadata{Scope: id.DirtyScope(), RepositoryID: id.RepositoryID, HeadCommit: "pre"}, Files: map[string]layers.File{"not-in-repo.go": {Deleted: true}}}
	if _, err := layers.NewStore(g.LayerStorage()).ReplaceRepository(ctx, pre, 0); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	saw := false
	limitedSync(t, db, state, r.Worktrees[1], func(ctx context.Context, s *embedded.BranchStore, _ embedded.MainBatch) error {
		saw = true
		got, err := layers.NewStore(s.LayerStorage()).Load(ctx, id.DirtyScope())
		if err != nil {
			return err
		}
		if len(got.Files) != 1 || !got.Files["not-in-repo.go"].Deleted {
			return fmt.Errorf("pinned %d files before main had an inventory", len(got.Files))
		}
		return nil
	})
	if !saw {
		t.Fatal("main was not published")
	}
	g, err = embedded.OpenLimitedStore(db, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := layers.NewStore(g.LayerStorage()).Load(ctx, id.DirtyScope())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || !got.Files["not-in-repo.go"].Deleted {
		t.Fatalf("dirty layer after first publication: %d files", len(got.Files))
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	limitedSync(t, db, state, r.Dir, nil)
	assertOversizedMain(t, db, r.Dir, limit)
}

func assertOversizedMain(t *testing.T, db, dir string, limit int) {
	t.Helper()
	ctx := context.Background()
	id, err := gitutil.ResolveIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	g, err := embedded.OpenLimitedStore(db, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	files, err := layers.NewStore(g.LayerStorage()).MainFiles(ctx, id.RepositoryID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) <= limit {
		t.Fatalf("main inventory %d does not exceed one transaction (%d)", len(files), limit)
	}
	dirty, err := layers.NewStore(g.LayerStorage()).LoadRepository(ctx, id.DirtyScope(), id.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirty.Files) != 0 {
		t.Fatalf("clean checkout dirty layer: %d", len(dirty.Files))
	}
	nodes, err := g.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFunction})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) == 0 {
		t.Fatal("no functions published")
	}
}
