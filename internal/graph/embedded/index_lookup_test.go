package embedded

import (
	"context"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"reflect"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestIndexedLookupLifecycle(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir()
	s, err := NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	n := &graph.Node{ID: "a", Name: "Alpha", QualifiedName: "p.Alpha", Type: graph.NodeFunction, FilePath: "p/a.go", Package: "p"}
	if err := s.ReplaceFile(ctx, n.FilePath, []*graph.Node{n}, nil); err != nil {
		t.Fatal(err)
	}
	check := func(name string, want int) {
		t.Helper()
		ns, err := s.NodesNamed(ctx, name)
		if err != nil || len(ns) != want {
			t.Fatalf("name %s: %v %v", name, ns, err)
		}
	}
	check("Alpha", 1)
	check("p.Alpha", 1)
	ns, err := s.NodesUnder(ctx, "p", false)
	if err != nil || len(ns) != 1 {
		t.Fatalf("directory %v %v", ns, err)
	}
	all, err := s.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ns, all) {
		t.Fatal("lookup changed node values")
	}
	n.Name = "Beta"
	n.QualifiedName = "p.Beta"
	if err := s.UpdateNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	check("Alpha", 0)
	check("Beta", 1)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewReadOnlyBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check("Beta", 1)
}

func TestDirectoryLookupUsesVisibleVersion(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, item := range []struct{ scope, path string }{{"main", "old/a.go"}, {"feature", "new/a.go"}} {
		if err := s.View(item.scope, []string{item.scope}).AddNode(ctx, &graph.Node{ID: "same", Name: "Alpha", Type: graph.NodeFunction, FilePath: item.path}); err != nil {
			t.Fatal(err)
		}
	}
	view := s.View("feature", []string{"feature", "main"})
	for _, lookup := range []func(context.Context, string) ([]*graph.Node, error){
		func(ctx context.Context, path string) ([]*graph.Node, error) { return view.NodesUnder(ctx, path, true) },
		view.DirectoryNames,
	} {
		old, err := lookup(ctx, "old")
		if err != nil || len(old) != 0 {
			t.Fatalf("lower version leaked: %v %v", old, err)
		}
		current, err := lookup(ctx, "new")
		if err != nil || len(current) != 1 || current[0].FilePath != "new/a.go" {
			t.Fatalf("visible version: %v %v", current, err)
		}
	}
}

func TestLookupBackfillAndColdLayerBudget(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir()
	s, err := NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []*graph.Node{{ID: "a", Name: "Alpha", Type: graph.NodeFunction, FilePath: "p/a.go"}, {ID: "b", Name: "Beta", Type: graph.NodeFunction, FilePath: "q/b.go"}} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	// Model an old index with graph rows but none of the new derived families.
	if err := s.db.Update(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		var keys [][]byte
		for it.Rewind(); it.Valid(); it.Next() {
			key := it.Item().KeyCopy(nil)
			if strings.HasPrefix(string(key), lookupPrefix) || strings.HasPrefix(string(key), presencePrefix) || strings.HasPrefix(string(key), countPrefix) || strings.HasPrefix(string(key), "lookup-schema") {
				keys = append(keys, key)
			}
		}
		for _, key := range keys {
			if err := txn.Delete(key); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewReadOnlyBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	ns, err := s.NodesNamed(ctx, "Alpha")
	if err != nil || len(ns) != 1 {
		t.Fatalf("backfill %v %v", ns, err)
	}
	c, err := s.KeywordCandidates(ctx, []string{"alpha"})
	if err != nil || c.Scanned != 2 || len(c.Names) != 1 {
		t.Fatalf("backfill counts %+v %v", c, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	f := layers.File{Blob: "blob", ParserVersion: "test", ConfigHash: "cfg"}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"p/a.go": f}}
	if err := s.LayerStorage().Cache().Put(ctx, layers.CacheKey(m.Metadata, "p/a.go", f), &parsecache.Entry{FilePath: "p/a.go", Nodes: []*graph.Node{{ID: "new", Name: "Renamed", Type: graph.NodeFunction, FilePath: "p/a.go"}, {ID: "endpoint", Name: "GET", Type: graph.NodeAPIEndpoint, FilePath: "p/a.go", Properties: map[string]string{"path": "/items"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := layers.NewStore(s.LayerStorage()).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	builds, visits := 0, 0
	ctx = layers.WithIndexBuildObserver(ctx, func(string) { builds++ })
	ctx = WithLookupObserver(ctx, func(scope string) {
		if scope == "main" {
			visits++
		}
	})
	view := s.View("feature", []string{"feature", "main"})
	entries, err := view.SymbolsNamed(ctx, "/items")
	if err != nil || len(entries) != 1 || entries[0].NodeID != "endpoint" {
		t.Fatalf("endpoint symbol path: %v %v", entries, err)
	}
	for j := 0; j < 3; j++ {
		ns, err := view.NodesNamed(ctx, "Renamed")
		if err != nil || len(ns) != 1 {
			t.Fatalf("layer %v %v", ns, err)
		}
		old, err := view.NodesNamed(ctx, "Alpha")
		if err != nil || len(old) != 0 {
			t.Fatalf("hidden main %v %v", old, err)
		}
	}
	if builds != 1 {
		t.Fatalf("builds %d", builds)
	}
	if visits > 12 {
		t.Fatalf("main visits %d", visits)
	}
}
