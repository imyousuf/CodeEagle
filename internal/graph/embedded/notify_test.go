package embedded

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestCommittedNotificationsCoverViewsAndRollback(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	var changes []NodeChange
	stop := s.OnCommitted(func(c NodeChange) { changes = append(changes, c) })
	defer stop()
	v := s.View("feature", []string{"feature"})
	n := &graph.Node{ID: "n", Name: "Old", Type: graph.NodeFunction, FilePath: "f.go"}
	if err := v.AddNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	n.Name = "mutated by caller"
	if len(changes) != 1 || changes[0].Scope != "feature" || changes[0].Generation != 1 || changes[0].Upserts[0].Name != "Old" {
		t.Fatalf("commit %+v", changes)
	}
	if err := v.ReplaceFile(ctx, "f.go", []*graph.Node{nil}, nil); err == nil {
		t.Fatal("expected rollback")
	}
	if len(changes) != 1 {
		t.Fatal("rollback notified")
	}
	attempts := 0
	err := v.update(func(txn *badger.Txn) error {
		attempts++
		if attempts == 1 {
			return badger.ErrConflict
		}
		return txn.Set(nodeKey("feature", "raw"), []byte(`{"id":"raw","type":"Function","name":"Raw"}`))
	})
	if err != nil || attempts != 2 || len(changes) != 2 || changes[1].Generation != 2 || !changes[1].Reset {
		t.Fatalf("retry %+v %d %v", changes, attempts, err)
	}
	err = v.update(func(*badger.Txn) error { return errors.New("abort") })
	if err == nil || len(changes) != 2 {
		t.Fatal("failed transaction notified")
	}
	if err := v.DeleteByBranch("feature"); err != nil {
		t.Fatal(err)
	}
	for _, c := range changes[2:] {
		if !c.Reset {
			t.Fatal("branch deletion must reset scope")
		}
	}
}

// Allocations count scope traversal independently of timing: growing the scope
// 64-fold must not grow per-record administrative transaction allocations.
func TestAdministrativeNotificationsHaveConstantWork(t *testing.T) {
	measure := func(count int) float64 {
		s := newTestStore(t)
		if err := s.db.Update(func(txn *badger.Txn) error {
			for j := 0; j < count; j++ {
				if err := txn.Set(nodeKey(s.writeBranch, fmt.Sprint(j)), []byte(`{"id":"x"}`)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		resets := 0
		stop := s.OnCommitted(func(c NodeChange) {
			if !c.Reset || len(c.Upserts) != 0 || len(c.Deleted) != 0 {
				t.Errorf("expected constant-size reset: %+v", c)
			}
			resets++
		})
		defer stop()
		allocs := testing.AllocsPerRun(10, func() {
			if err := s.update(func(txn *badger.Txn) error { return txn.Set([]byte("admin-record"), []byte("value")) }); err != nil {
				t.Fatal(err)
			}
		})
		if resets != 11 {
			t.Fatalf("resets %d", resets)
		}
		if err := s.DeleteByBranch(s.writeBranch); err != nil {
			t.Fatal(err)
		}
		return allocs
	}
	small, large := measure(16), measure(1024)
	if large > small*2+100 {
		t.Fatalf("scope-size-dependent work: %.0f -> %.0f allocations", small, large)
	}
	t.Logf("administrative allocations/transaction: 16 nodes %.0f, 1024 nodes %.0f", small, large)
}

func TestMigrationAndBranchDeletionEmitOnlyResets(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const count = 128
	for j := 0; j < count; j++ {
		if err := s.AddNode(ctx, &graph.Node{ID: fmt.Sprint(j), Name: fmt.Sprint(j), Type: graph.NodeFunction, FilePath: fmt.Sprintf("/fixture/pkg/%d.go", j)}); err != nil {
			t.Fatal(err)
		}
	}
	resets := 0
	stop := s.OnCommitted(func(c NodeChange) {
		if !c.Reset || len(c.Upserts) > 0 || len(c.Deleted) > 0 {
			t.Errorf("enumerated nodes during admin write: %+v", c)
		}
		resets++
	})
	defer stop()
	result, err := s.MigrateAbsToRelPaths(ctx, []string{"/fixture"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.NodesMigrated != count || resets != 2*count {
		t.Fatalf("migrated %d, reset events %d", result.NodesMigrated, resets)
	}
	before := resets
	if err := s.DeleteByBranch(s.writeBranch); err != nil {
		t.Fatal(err)
	}
	if resets <= before {
		t.Fatal("deletion did not reset")
	}
	t.Logf("migration: %d records, %d constant-size events; deletion: %d batch events", count, before, resets-before)
}

func TestTrackedEmptyWritesDoNotReset(t *testing.T) {
	s := newTestStore(t)
	events := 0
	stop := s.OnCommitted(func(c NodeChange) {
		events++
		if c.Reset || len(c.Upserts) > 0 || len(c.Deleted) > 0 {
			t.Errorf("unexpected reset: %+v", c)
		}
	})
	defer stop()
	if err := s.updateTracked(func(*badger.Txn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceFile(context.Background(), "missing.go", nil, nil); err != nil {
		t.Fatal(err)
	}
	if events != 2 {
		t.Fatal(events)
	}
}

func TestCommittedNotificationsConflictAtCommit(t *testing.T) {
	s := newTestStore(t)
	var events []NodeChange
	stop := s.OnCommitted(func(c NodeChange) { events = append(events, c) })
	defer stop()
	attempts := 0
	err := s.update(func(txn *badger.Txn) error {
		attempts++
		if attempts == 1 {
			// Change a key read by this transaction after its read timestamp.
			if err := s.db.Update(func(other *badger.Txn) error {
				var b [8]byte
				binary.BigEndian.PutUint64(b[:], 0)
				return other.Set(generationKey(s.writeBranch), b[:])
			}); err != nil {
				return err
			}
		}
		return txn.Set(nodeKey(s.writeBranch, "n"), []byte(`{"id":"n","type":"Function","name":"Name"}`))
	})
	if err != nil || attempts != 2 || len(events) != 1 || events[0].Generation != 1 || !events[0].Reset {
		t.Fatalf("attempts %d events %+v err %v", attempts, events, err)
	}
}

func TestCommittedNotificationsFollowFileChunks(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil).WithMemTableSize(1 << 20).WithValueThreshold(16 << 10))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &BranchStore{db: db, notify: newNotifications(), writeBranch: "main", readBranches: []string{"main"}}
	var nodes []*graph.Node
	for j := 0; j < 100; j++ {
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("%03d-%s", j, strings.Repeat("x", 2000)), Type: graph.NodeFunction, FilePath: "large.go", DocComment: strings.Repeat("v", 8000)})
	}
	last := uint64(0)
	events := 0
	visible := map[string]bool{}
	stop := s.OnCommitted(func(c NodeChange) {
		if c.Generation != last+1 {
			t.Errorf("out of order generation %d after %d", c.Generation, last)
		}
		last = c.Generation
		events++
		for _, n := range c.Upserts {
			visible[n.ID] = true
		}
		for _, id := range c.Deleted {
			delete(visible, id)
		}
		got, err := s.QueryNodes(context.Background(), graph.NodeFilter{})
		if err != nil || len(got) != len(visible) {
			t.Errorf("notification differs from commit: %d vs %d, %v", len(got), len(visible), err)
		}
	})
	defer stop()
	if err := s.ReplaceFile(context.Background(), "large.go", nodes, nil); err != nil {
		t.Fatal(err)
	}
	if len(visible) != len(nodes) || events < 2 {
		t.Fatalf("chunks %d nodes %d", events, len(visible))
	}
	if err := s.DeleteByFile(context.Background(), "large.go"); err != nil {
		t.Fatal(err)
	}
	if len(visible) != 0 {
		t.Fatal("chunked deletion not notified")
	}
}

func TestCommittedNotificationsReplaceAndRescope(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	var mu sync.Mutex
	var changes []NodeChange
	stop := s.OnCommitted(func(c NodeChange) { mu.Lock(); changes = append(changes, c); mu.Unlock() })
	defer stop()
	if err := s.ReplaceFile(ctx, "f.go", []*graph.Node{{ID: "old", Type: graph.NodeFunction, FilePath: "f.go"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceFile(ctx, "f.go", []*graph.Node{{ID: "new", Type: graph.NodeFunction, FilePath: "f.go"}}, nil); err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || len(changes[1].Upserts) != 1 || changes[1].Upserts[0].ID != "new" || len(changes[1].Deleted) != 1 || changes[1].Deleted[0] != "old" {
		t.Fatalf("replace %+v", changes)
	}
	from := s.View("legacy", []string{"legacy"})
	if err := from.AddNode(ctx, &graph.Node{ID: "meeting", Name: "Meet", Type: graph.NodeMeeting}); err != nil {
		t.Fatal(err)
	}
	before := len(changes)
	if _, err := s.Rescope("legacy", MeetingScope, false); err != nil {
		t.Fatal(err)
	}
	added, removed := false, false
	for _, c := range changes[before:] {
		if c.Scope == MeetingScope && c.Reset {
			added = true
		}
		if c.Scope == "legacy" && c.Reset {
			removed = true
		}
	}
	if !added || !removed {
		t.Fatalf("rescope events %+v", changes[before:])
	}
}
