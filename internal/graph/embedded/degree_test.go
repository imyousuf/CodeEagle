package embedded

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func degreeUpgradeFixture(tb testing.TB, count int) *badger.DB {
	tb.Helper()
	opts := graphWriterOptions(tb.TempDir()).WithLogger(nil)
	if count < 10000 {
		opts = opts.WithMemTableSize(1 << 20).WithValueThreshold(1024)
	}
	db, err := badger.Open(opts)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { db.Close() })
	wb := db.NewWriteBatch()
	wb.SetMaxPendingTxns(1)
	defer wb.Cancel()
	for i := 0; i < count; i++ {
		n := graph.Node{ID: fmt.Sprintf("n%08d", i), Type: graph.NodeFunction}
		data, _ := json.Marshal(n)
		if err := wb.Set(nodeKey("main", n.ID), data); err != nil {
			tb.Fatal(err)
		}
		for j, target := range []string{n.ID, fmt.Sprintf("n%08d", (i+1)%count), "absent"} {
			e := graph.Edge{ID: fmt.Sprintf("e%08d-%d", i, j), SourceID: n.ID, TargetID: target, Type: graph.EdgeCalls}
			data, _ := json.Marshal(e)
			if err := wb.Set(edgeKey("main", e.ID), data); err != nil {
				tb.Fatal(err)
			}
		}
	}
	if err := wb.Flush(); err != nil {
		tb.Fatal(err)
	}
	return db
}

func TestDegreeBulkBackfillLimitedTransactions(t *testing.T) {
	db := degreeUpgradeFixture(t, 3000)
	for repeat := 0; repeat < 2; repeat++ {
		if err := db.Update(func(txn *badger.Txn) error { return txn.Delete([]byte(degreeSchemaKey)) }); err != nil {
			t.Fatal(err)
		}
		if err := backfillDegrees(db); err != nil {
			t.Fatal(err)
		}
		if err := db.View(func(txn *badger.Txn) error {
			for i := 0; i < 3000; i++ {
				id := fmt.Sprintf("n%08d", i)
				for _, valid := range []bool{false, true} {
					got, err := storedDegreeKind(txn, "main", id, valid)
					want := uint64(4)
					if valid {
						want = 3
					}
					if err != nil || got != want {
						t.Fatalf("%s valid=%t got=%d want=%d err=%v", id, valid, got, want, err)
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func BenchmarkDegreeBackfillMillion(b *testing.B) {
	for _, mode := range []string{"legacy", "batched"} {
		b.Run(mode, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				db := degreeUpgradeFixture(b, 1_000_000)
				if mode == "legacy" {
					if err := db.Update(func(txn *badger.Txn) error { return txn.Set([]byte(searchSchemaKey), []byte{1}) }); err != nil {
						b.Fatal(err)
					}
				}
				b.StartTimer()
				if err := backfillDegrees(db); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				if err := db.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestStoredDegreeTracksEdgeMutations(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	check := func() {
		t.Helper()
		for _, id := range []string{"a", "b", "c"} {
			edges, err := s.GetEdges(ctx, id, "")
			if err != nil {
				t.Fatal(err)
			}
			var got uint64
			err = s.db.View(func(txn *badger.Txn) error { var e error; got, e = storedDegree(txn, "main", id); return e })
			if err != nil || got != uint64(len(edges)) {
				t.Fatalf("%s: degree %d, edges %d, err %v", id, got, len(edges), err)
			}
		}
	}
	for _, e := range []*graph.Edge{
		{ID: "self", SourceID: "a", TargetID: "a", Type: graph.EdgeCalls},
		{ID: "pair", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls},
		{ID: "pair", SourceID: "b", TargetID: "c", Type: graph.EdgeCalls},
	} {
		if err := s.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
		check()
	}
	if err := s.DeleteEdge(ctx, "self"); err != nil {
		t.Fatal(err)
	}
	check()
	for _, id := range []string{"a", "b", "c"} {
		if err := s.AddNode(ctx, &graph.Node{ID: id, Name: id, FilePath: id + ".go", Type: graph.NodeFunction}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ReplaceFile(ctx, "b.go", []*graph.Node{{ID: "b", Name: "b", FilePath: "b.go", Type: graph.NodeFunction}}, nil); err != nil {
		t.Fatal(err)
	}
	check()
	if err := s.ReplaceLinkedEdges(ctx, "a.go", []*graph.Edge{{ID: "linked", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls, Properties: map[string]string{"linker_lane": "test"}}}); err != nil {
		t.Fatal(err)
	}
	check()
	if err := s.PublishMain(ctx, MainBatch{Linked: map[string][]*graph.Edge{"a.go": {{ID: "linked", SourceID: "a", TargetID: "c", Type: graph.EdgeCalls, Properties: map[string]string{"linker_lane": "test"}}}}}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestDegreeBackfillIsRepeatable(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := context.Background()
	if err := s.AddEdge(ctx, &graph.Edge{ID: "e", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.db.Update(func(txn *badger.Txn) error { return txn.Delete([]byte(degreeSchemaKey)) }); err != nil {
			t.Fatal(err)
		}
		if err := backfillDegrees(s.db); err != nil {
			t.Fatal(err)
		}
		if err := s.db.View(func(txn *badger.Txn) error {
			for _, id := range []string{"a", "b"} {
				n, err := storedDegree(txn, "main", id)
				if err != nil {
					return err
				}
				if n != 1 {
					t.Fatalf("%s degree=%d", id, n)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDegreeCountsSnapshotAndFallback(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	e := &graph.Edge{ID: "e", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls}
	if err := s.AddEdge(ctx, e); err != nil {
		t.Fatal(err)
	}
	err = s.Snapshot(ctx, func(snapshot context.Context) error {
		if err := s.DeleteEdge(ctx, "e"); err != nil {
			return err
		}
		counts, ready, err := s.DegreeCounts(snapshot, []string{"a", "b", "missing"})
		if err != nil || !ready || len(counts) != 3 || counts[0] != 1 || counts[1] != 1 || counts[2] != 0 {
			t.Fatalf("snapshot counts %v ready=%t err=%v", counts, ready, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	counts, ready, err := s.DegreeCounts(ctx, []string{"a"})
	if err != nil || !ready || counts[0] != 0 {
		t.Fatalf("current counts %v ready=%t err=%v", counts, ready, err)
	}
	if _, ready, err := s.View("branch", []string{"branch", "main"}).DegreeCounts(ctx, []string{"a"}); err != nil || ready {
		t.Fatalf("multiscope ready=%t err=%v", ready, err)
	}
	if err := s.db.Update(func(txn *badger.Txn) error { return txn.Delete([]byte(degreeSchemaKey)) }); err != nil {
		t.Fatal(err)
	}
	if _, ready, err := s.DegreeCounts(ctx, []string{"a"}); err != nil || ready {
		t.Fatalf("pending upgrade ready=%t err=%v", ready, err)
	}
}

func TestAggregateValidDegreeEndpointLifecycle(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for _, e := range []*graph.Edge{{ID: "e", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls}, {ID: "self", SourceID: "a", TargetID: "a", Type: graph.EdgeCalls}} {
		if err := s.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want uint64) {
		t.Helper()
		err := s.db.View(func(txn *badger.Txn) error {
			n, err := storedDegreeKind(txn, "main", "a", true)
			if err != nil {
				return err
			}
			if n != want {
				t.Fatalf("valid degree %d want %d", n, want)
			}
			ordinal, err := searchNumber(txn, searchKey("id", "main", "a"))
			if err != nil {
				return err
			}
			if ordinal != 0 {
				a := SearchAggregate{txn: txn, scope: "main", layered: true, columns: map[string]SearchSet{}}
				columns, err := a.DegreeColumns()
				if err != nil {
					return err
				}
				got := uint64(0)
				for bit, set := range columns {
					if set.Has(ordinal) {
						got |= 1 << uint(bit)
					}
				}
				if got != want {
					t.Fatalf("degree bits %d want %d", got, want)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check(0)
	if err := s.AddNode(ctx, &graph.Node{ID: "a", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := s.AddNode(ctx, &graph.Node{ID: "b", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	check(2)
	if err := s.DeleteNode(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := s.DeleteEdge(ctx, "self"); err != nil {
		t.Fatal(err)
	}
	check(0)
}
