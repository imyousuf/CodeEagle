package embedded

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type replacer interface {
	ReplaceFile(context.Context, string, []*graph.Node, []*graph.Edge) error
}

func replace(t *testing.T, s *BranchStore, path string, ns []*graph.Node, es []*graph.Edge) error {
	t.Helper()
	r, ok := any(s).(replacer)
	if !ok {
		t.Fatal("BranchStore does not implement ReplaceFile")
	}
	return r.ReplaceFile(context.Background(), path, ns, es)
}

func seedReplacement(t *testing.T, s *BranchStore) {
	t.Helper()
	ctx := context.Background()
	for _, n := range []*graph.Node{
		{ID: "old", Type: graph.NodeFunction, FilePath: "a.go", Package: "oldpkg", Properties: map[string]string{graph.PropArchRole: "oldrole"}},
		{ID: "other", Type: graph.NodeFunction, FilePath: "b.go"},
	} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []*graph.Edge{
		{ID: "out", Type: graph.EdgeCalls, SourceID: "old", TargetID: "other"},
		{ID: "in", Type: graph.EdgeCalls, SourceID: "other", TargetID: "old"},
		{ID: "self", Type: graph.EdgeCalls, SourceID: "old", TargetID: "old"},
	} {
		if err := s.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
}

// Characterize the old deletion contract before batching: incoming edges are
// removed too, and deletion affects only the write scope.
func TestDeleteByFileContract(t *testing.T) {
	s := newTestStore(t)
	seedReplacement(t, s)
	branch := s.View("feature", []string{"feature", s.writeBranch})
	if err := branch.DeleteByFile(context.Background(), "a.go"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetNode(context.Background(), "old"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteByFile(context.Background(), "a.go"); err != nil {
		t.Fatal(err)
	}
	assertOldFileGone(t, s)
	if err := s.DeleteByFile(context.Background(), "a.go"); err != nil {
		t.Fatal(err)
	}
}

func assertOldFileGone(t *testing.T, s *BranchStore) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.GetNode(ctx, "old"); err == nil {
		t.Error("old node survived")
	}
	if _, err := s.GetNode(ctx, "other"); err != nil {
		t.Fatal(err)
	}
	es, err := s.GetEdges(ctx, "other", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 0 {
		t.Errorf("old edges survived: %v", es)
	}
	err = s.db.View(func(txn *badger.Txn) error {
		for _, key := range [][]byte{indexTypeKey(s.writeBranch, graph.NodeFunction, "old"), indexFileKey(s.writeBranch, "a.go", "old"), indexPkgKey(s.writeBranch, "oldpkg", "old"), indexRoleKey(s.writeBranch, "oldrole", "old")} {
			if _, err := txn.Get(key); !errors.Is(err, badger.ErrKeyNotFound) {
				t.Errorf("stale index %q: %v", key, err)
			}
		}
		for _, id := range []string{"out", "in", "self"} {
			if _, err := txn.Get(edgeKey(s.writeBranch, id)); !errors.Is(err, badger.ErrKeyNotFound) {
				t.Errorf("edge %s survived: %v", id, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestReplaceFileAtomicAndScoped(t *testing.T) {
	s := newTestStore(t)
	seedReplacement(t, s)
	// Keep a snapshot open over replacement: it must retain the old graph.
	before := s.db.NewTransaction(false)
	defer before.Discard()
	nodes := []*graph.Node{{ID: "new", Type: graph.NodeMethod, FilePath: "a.go", Package: "newpkg", Properties: map[string]string{graph.PropArchRole: "newrole"}}}
	edges := []*graph.Edge{{ID: "newedge", Type: graph.EdgeCalls, SourceID: "new", TargetID: "other"}}
	if err := replace(t, s, "a.go", nodes, edges); err != nil {
		t.Fatal(err)
	}
	if _, err := before.Get(nodeKey(s.writeBranch, "old")); err != nil {
		t.Fatal(err)
	}
	if _, err := before.Get(nodeKey(s.writeBranch, "new")); !errors.Is(err, badger.ErrKeyNotFound) {
		t.Fatalf("snapshot saw new node: %v", err)
	}
	if _, err := s.GetNode(context.Background(), "old"); err == nil {
		t.Fatal("old node survived")
	}
	// All new records, including secondary indexes, have one commit version.
	if err := s.db.View(func(txn *badger.Txn) error {
		var version uint64
		for _, key := range [][]byte{nodeKey(s.writeBranch, "new"), indexTypeKey(s.writeBranch, graph.NodeMethod, "new"), indexFileKey(s.writeBranch, "a.go", "new"), indexPkgKey(s.writeBranch, "newpkg", "new"), indexRoleKey(s.writeBranch, "newrole", "new"), edgeKey(s.writeBranch, "newedge"), indexEdgeKey(s.writeBranch, "new", graph.EdgeCalls, "newedge"), indexReverseEdgeKey(s.writeBranch, "other", graph.EdgeCalls, "newedge")} {
			item, err := txn.Get(key)
			if err != nil {
				return err
			}
			if version == 0 {
				version = item.Version()
			}
			if item.Version() != version {
				t.Errorf("multiple commits for small replacement")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	branch := s.View("feature", []string{"feature", s.writeBranch})
	if err := replace(t, branch, "a.go", []*graph.Node{{ID: "branch", Type: graph.NodeFunction, FilePath: "a.go"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetNode(context.Background(), "new"); err != nil {
		t.Fatal("branch replacement changed main:", err)
	}
	if err := replace(t, s, "a.go", nil, nil); err != nil {
		t.Fatal(err)
	}
	assertOldFileGone(t, s)
}

func TestReplaceFileRejectsBeforeDeleting(t *testing.T) {
	s := newTestStore(t)
	seedReplacement(t, s)
	for _, ns := range [][]*graph.Node{
		{nil}, {{ID: "bad", FilePath: "a.go", Metrics: map[string]float64{"nan": math.NaN()}}},
		{{ID: strings.Repeat("k", 70000), FilePath: "a.go"}},
	} {
		if err := replace(t, s, "a.go", ns, nil); err == nil {
			t.Error("invalid node accepted")
		}
	}
	if err := replace(t, s, "a.go", nil, []*graph.Edge{nil}); err == nil {
		t.Error("nil edge accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := any(s).(replacer)
	if err := r.ReplaceFile(ctx, "a.go", nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled replacement: %v", err)
	}
	if _, err := s.GetNode(context.Background(), "old"); err != nil {
		t.Fatal("failed replacement deleted old file:", err)
	}
	es, err := s.GetEdges(context.Background(), "old", "")
	if err != nil || len(es) != 3 {
		t.Fatalf("edges lost: %v %v", es, err)
	}
}

func TestReplaceFileReusesIDsAndCleansIndexes(t *testing.T) {
	s := newTestStore(t)
	seedReplacement(t, s)
	ctx := context.Background()
	ns := []*graph.Node{
		{ID: "old", Type: graph.NodeMethod, FilePath: "a.go", Package: "newpkg", Properties: map[string]string{graph.PropArchRole: "newrole"}},
		// Shared nodes can appear in parser output without belonging to a.go.
		{ID: "other", Type: graph.NodeFunction, FilePath: "b.go", Package: "shared"},
	}
	es := []*graph.Edge{{ID: "out", Type: graph.EdgeImports, SourceID: "other", TargetID: "old"}}
	if err := replace(t, s, "a.go", ns, es); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetNode(ctx, "old")
	if err != nil || got.Type != graph.NodeMethod {
		t.Fatalf("reused node: %+v %v", got, err)
	}
	edges, err := s.GetEdges(ctx, "old", "")
	if err != nil || len(edges) != 1 || edges[0].Type != graph.EdgeImports {
		t.Fatalf("reused edge: %+v %v", edges, err)
	}
	if err := s.db.View(func(txn *badger.Txn) error {
		for _, key := range [][]byte{
			indexTypeKey(s.writeBranch, graph.NodeFunction, "old"),
			indexPkgKey(s.writeBranch, "oldpkg", "old"),
			indexRoleKey(s.writeBranch, "oldrole", "old"),
			indexEdgeKey(s.writeBranch, "old", graph.EdgeCalls, "out"),
			indexReverseEdgeKey(s.writeBranch, "other", graph.EdgeCalls, "out"),
		} {
			if _, err := txn.Get(key); !errors.Is(err, badger.ErrKeyNotFound) {
				t.Errorf("old index remains: %q (%v)", key, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReplaceFileChunksOnlyAtBadgerLimit(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil).WithMemTableSize(1 << 20).WithValueThreshold(16 << 10))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := &BranchStore{db: db, writeBranch: "main", readBranches: []string{"main"}}
	var ns []*graph.Node
	for i := 0; i < 100; i++ {
		ns = append(ns, &graph.Node{ID: fmt.Sprintf("%03d-%s", i, strings.Repeat("x", 2000)), Type: graph.NodeFunction, FilePath: "large.go", DocComment: strings.Repeat("v", 8000)})
	}
	// Prove this fixture actually exceeds Badger's limit.
	txn := db.NewTransaction(true)
	var limitErr error
	for _, n := range ns {
		if limitErr = txn.Set(nodeKey("main", n.ID), []byte(n.DocComment)); limitErr != nil {
			break
		}
	}
	txn.Discard()
	if !errors.Is(limitErr, badger.ErrTxnTooBig) {
		t.Fatalf("fixture did not exceed txn limit: %v", limitErr)
	}
	var es []*graph.Edge
	for i, n := range ns {
		es = append(es, &graph.Edge{ID: fmt.Sprintf("edge-%d", i), Type: graph.EdgeCalls, SourceID: n.ID, TargetID: ns[(i+1)%len(ns)].ID})
	}
	if err := replace(t, s, "large.go", ns, es); err != nil {
		t.Fatal(err)
	}
	got, err := s.QueryNodes(context.Background(), graph.NodeFilter{FilePath: "large.go"})
	if err != nil || len(got) != len(ns) {
		t.Fatalf("chunked insert: %d %v", len(got), err)
	}
	versions := map[uint64]bool{}
	if err := db.View(func(txn *badger.Txn) error {
		for _, n := range ns {
			item, err := txn.Get(nodeKey("main", n.ID))
			if err != nil {
				return err
			}
			versions[item.Version()] = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(versions) < 2 {
		t.Fatal("large replacement did not commit multiple chunks")
	}
	// Long IDs make the deletes themselves exceed the same transaction limit.
	if err := s.DeleteByFile(context.Background(), "large.go"); err != nil {
		t.Fatal(err)
	}
	got, err = s.QueryNodes(context.Background(), graph.NodeFilter{})
	if err != nil || len(got) != 0 {
		t.Fatalf("chunked delete: %d %v", len(got), err)
	}
	if err := db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if string(it.Item().Key()) == string(generationKey("main")) {
				continue
			}
			t.Errorf("keys remain after chunked delete: %q", it.Item().Key())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An index written by older code can hold rows whose edge record is gone.
// Replacing the file must remove those rows instead of failing: a sync that
// stops on one stale row can never repair the index. Rows under the other
// endpoint ("other") cannot be found without the edge record; they go when
// that file is replaced, and readers already skip them.
func TestReplaceFileDropsRowsOfMissingEdges(t *testing.T) {
	s := newTestStore(t)
	seedReplacement(t, s)
	b := s.writeBranch
	if err := s.db.Update(func(txn *badger.Txn) error {
		for _, id := range []string{"out", "in"} {
			if err := txn.Delete(edgeKey(b, id)); err != nil {
				return err
			}
		}
		return txn.Set(fileIndexKey(prefixOwner, b, "a.go", "gone"), nil)
	}); err != nil {
		t.Fatal(err)
	}
	ns := []*graph.Node{{ID: "old", Type: graph.NodeFunction, FilePath: "a.go"}}
	if err := replace(t, s, "a.go", ns, nil); err != nil {
		t.Fatalf("replace over stale index rows: %v", err)
	}
	if err := s.db.View(func(txn *badger.Txn) error {
		for _, key := range [][]byte{
			indexEdgeKey(b, "old", graph.EdgeCalls, "out"),
			indexReverseEdgeKey(b, "old", graph.EdgeCalls, "in"),
			fileIndexKey(prefixOwner, b, "a.go", "gone"),
		} {
			if _, err := txn.Get(key); !errors.Is(err, badger.ErrKeyNotFound) {
				t.Errorf("stale row remains: %q (%v)", key, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An owner row whose edge is gone must not fail a reader or the linker's
// replacement of a file's linked edges; the replacement also removes it.
func TestStaleOwnerRowsAreSkippedAndDropped(t *testing.T) {
	s := newTestStore(t)
	seedReplacement(t, s)
	ctx := context.Background()
	b := s.writeBranch
	stale := fileIndexKey(prefixOwner, b, "a.go", "gone")
	if err := s.db.Update(func(txn *badger.Txn) error { return txn.Set(stale, nil) }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OwnedEdges(ctx, "a.go"); err != nil {
		t.Fatalf("OwnedEdges over a stale row: %v", err)
	}
	if err := s.ReplaceLinkedEdges(ctx, "a.go", nil); err != nil {
		t.Fatalf("ReplaceLinkedEdges over a stale row: %v", err)
	}
	if err := s.db.View(func(txn *badger.Txn) error {
		if _, err := txn.Get(stale); !errors.Is(err, badger.ErrKeyNotFound) {
			t.Errorf("stale owner row remains (%v)", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
