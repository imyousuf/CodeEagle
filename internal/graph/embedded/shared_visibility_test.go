package embedded

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func visibilityFixture(t testing.TB, count int) (*BranchStore, []*graph.Node) {
	t.Helper()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	wb := s.db.NewWriteBatch()
	defer wb.Cancel()
	var nodes []*graph.Node
	for i := 0; i < count; i++ {
		n := &graph.Node{ID: fmt.Sprintf("shared%06d", i), Name: "Common", Type: graph.NodeDirectory, FilePath: "directory", Properties: map[string]string{parserShared: "true", "derived": "retained"}}
		nodes = append(nodes, n)
		for _, path := range []string{"a.go", "b.go", "c.go"} {
			source := *n
			source.Properties = map[string]string{"source": path}
			data, _ := json.Marshal(source)
			if err := wb.Set(sharedKey("sn", "main", n.ID, path), data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := wb.Flush(); err != nil {
		t.Fatal(err)
	}
	return s, nodes
}

// Freeze the old visibility implementation as the oracle for source order,
// masking, and the canonical node's derived properties.
func legacySharedVisibility(ctx context.Context, v *maskedView, n *graph.Node, rank int) (*graph.Node, error) {
	var result *graph.Node
	err := v.store.read(ctx, func(txn *badger.Txn) error {
		cs, err := sharedContributors(txn, v.scopes[rank].name, n.ID)
		if err != nil {
			return err
		}
		for i, path := range slices.Sorted(maps.Keys(cs)) {
			if v.visible(path, rank) {
				result = cs[path]
				if i == 0 {
					result = n
				}
				break
			}
		}
		return nil
	})
	return result, err
}

func TestSharedVisibilityReusesScopeIterator(t *testing.T) {
	s, nodes := visibilityFixture(t, 60)
	nodes = append(nodes, &graph.Node{ID: "missing", Properties: map[string]string{parserShared: "true"}})
	for _, masked := range [][]string{nil, {"a.go"}, {"b.go"}, {"a.go", "b.go"}, {"a.go", "b.go", "c.go"}} {
		v := &maskedView{store: s, scopes: []readScope{{name: "layer", index: &layers.Index{}}, {name: "main"}}, owners: map[string]int{}}
		for _, path := range masked {
			v.owners[path] = 0
		}
		if err := s.Snapshot(context.Background(), func(ctx context.Context) error {
			for _, n := range nodes {
				want, err := legacySharedVisibility(ctx, v, n, 1)
				if err != nil {
					return err
				}
				got, err := v.visibleNode(ctx, n, 1)
				if err != nil {
					return err
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("masked=%v got=%+v want=%+v", masked, got, want)
				}
			}
			held := ctx.Value(snapshotKey{}).(snapshotTxn)
			if len(held.sharedReaders) != 1 {
				t.Fatalf("opened %d scope readers", len(held.sharedReaders))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSharedVisibilityReaderKeepsSnapshot(t *testing.T) {
	s, nodes := visibilityFixture(t, 1)
	v := &maskedView{store: s, scopes: []readScope{{name: "main"}}, owners: map[string]int{}}
	n := nodes[0]
	if err := s.Snapshot(context.Background(), func(ctx context.Context) error {
		got, err := v.visibleNode(ctx, n, 0)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(got, n) {
			t.Fatal("canonical enrichment lost")
		}
		if err := s.db.Update(func(txn *badger.Txn) error {
			return txn.Delete(sharedKey("sn", "main", n.ID, "a.go"))
		}); err != nil {
			return err
		}
		got, err = v.visibleNode(ctx, n, 0)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(got, n) {
			t.Fatal("reused reader changed snapshots")
		}
		// Mask the first remaining source only in the new snapshot. The old
		// snapshot still has a.go and keeps canonical enrichment.
		v.owners["b.go"] = -1
		fresh, err := v.visibleNode(context.Background(), n, 0)
		if err != nil {
			return err
		}
		if fresh == nil || fresh.Properties["source"] != "c.go" {
			t.Fatalf("fresh source: %+v", fresh)
		}
		got, err = v.visibleNode(ctx, n, 0)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(got, n) {
			t.Fatal("old snapshot lost a.go")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkSharedVisibility(b *testing.B) {
	s, nodes := visibilityFixture(b, 1000)
	v := &maskedView{store: s, scopes: []readScope{{name: "layer", index: &layers.Index{}}, {name: "main"}}, owners: map[string]int{"a.go": 0}}
	for _, legacy := range []bool{true, false} {
		b.Run(fmt.Sprintf("legacy=%t", legacy), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if err := s.Snapshot(context.Background(), func(ctx context.Context) error {
					for _, n := range nodes {
						var err error
						if legacy {
							_, err = legacySharedVisibility(ctx, v, n, 1)
						} else {
							_, err = v.visibleNode(ctx, n, 1)
						}
						if err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
