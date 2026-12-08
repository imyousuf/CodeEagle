package embedded

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"strings"
	"testing"
)

func TestOversizedLegacyRetirementSnapshotAndResume(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	open := func() *BranchStore {
		db, err := badger.Open(badger.DefaultOptions(root).WithLogger(nil).WithMemTableSize(1 << 20).WithValueThreshold(16 << 10))
		if err != nil {
			t.Fatal(err)
		}
		return &BranchStore{db: db, layerRuntime: &layerRuntime{}, writeBranch: "feature", readBranches: []string{"feature"}}
	}
	s := open()
	var ids []string
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("%03d-%s", i, strings.Repeat("x", 2000))
		ids = append(ids, id)
		if err := s.AddNode(ctx, &graph.Node{ID: id, Type: graph.NodeFunction, Name: "Old", FilePath: "old.go"}); err != nil {
			t.Fatal(err)
		}
	}
	// The real Badger limit, not merely a batching knob, rejects this deletion.
	txn := s.db.NewTransaction(true)
	var limitErr error
	for _, id := range ids {
		if limitErr = txn.Delete(nodeKey("feature", id)); limitErr != nil {
			break
		}
	}
	txn.Discard()
	if !errors.Is(limitErr, badger.ErrTxnTooBig) {
		t.Fatalf("fixture fits: %v", limitErr)
	}
	b := s.LayerStorage()
	f := layers.File{Blob: "new", ParserVersion: "test", ConfigHash: "config"}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"new.go": f, "old.go": {Deleted: true}}}
	if err := b.Cache().Put(ctx, layers.CacheKey(m.Metadata, "new.go", f), &parsecache.Entry{FilePath: "new.go", Nodes: []*graph.Node{{ID: "new", Type: graph.NodeFunction, Name: "New", FilePath: "new.go"}}, Edges: []*graph.Edge{{ID: "new-call", Type: graph.EdgeCalls, SourceID: "new", TargetID: "new"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(ctx, func(old context.Context) error {
		if _, err := layers.NewStore(b).ReplaceRepository(ctx, m, 0); err != nil {
			return err
		}
		oldNodes, err := s.QueryNodes(old, graph.NodeFilter{})
		if err != nil {
			return err
		}
		if len(oldNodes) != 100 {
			t.Fatalf("old snapshot: %d", len(oldNodes))
		}
		nodes, err := s.QueryNodes(ctx, graph.NodeFilter{})
		if err != nil {
			return err
		}
		if len(nodes) != 1 || nodes[0].ID != "new" {
			t.Fatalf("new snapshot exposed legacy: %+v", nodes)
		}
		if _, err := s.GetNode(ctx, ids[0]); err == nil {
			t.Fatal("GetNode exposed legacy")
		}
		physical, err := s.PhysicalView("feature", []string{"feature"}).QueryNodes(ctx, graph.NodeFilter{})
		if err != nil {
			return err
		}
		if len(physical) != 0 {
			t.Fatal("physical read exposed retired rows")
		}
		liveEdges, err := s.GetEdges(ctx, "new", graph.EdgeCalls)
		if err != nil || len(liveEdges) != 1 {
			t.Fatalf("layer edge: %v %v", liveEdges, err)
		}
		physicalEdges, err := s.PhysicalView("feature", []string{"feature"}).GetEdges(ctx, "new", graph.EdgeCalls)
		if err != nil || len(physicalEdges) != 0 {
			t.Fatalf("retired physical view borrowed layer edge cache: %v %v", physicalEdges, err)
		}
		var currentExport, oldExport bytes.Buffer
		if err := s.Export(ctx, &currentExport); err != nil {
			return err
		}
		if currentExport.Len() != 0 {
			t.Fatal("export exposed retired rows")
		}
		if err := s.Export(old, &oldExport); err != nil {
			return err
		}
		if oldExport.Len() == 0 {
			t.Fatal("old snapshot export lost legacy rows")
		}
		n, err := s.CleanupRetiredLayers(ctx, 7)
		if err != nil {
			return err
		}
		if n != 7 {
			t.Fatalf("cleanup bound: %d", n)
		}
		oldNodes, err = s.QueryNodes(old, graph.NodeFilter{})
		if err != nil {
			return err
		}
		if len(oldNodes) != 100 {
			t.Fatal("cleanup damaged old snapshot")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	for i := 0; i < 200; i++ {
		n, err := s.CleanupRetiredLayers(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	if err := s.db.View(func(txn *badger.Txn) error {
		for _, p := range retiredFamilies("feature") {
			it := txn.NewIterator(badger.DefaultIteratorOptions)
			it.Seek(p)
			remaining := it.ValidForPrefix(p)
			it.Close()
			if remaining {
				return fmt.Errorf("legacy keys remain: %q", p)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.GetNode(ctx, "new"); err != nil || n == nil {
		t.Fatalf("layer lost after cleanup: %+v %v", n, err)
	}
}
