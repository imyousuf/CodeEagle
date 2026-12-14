package embedded

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCanonicalPackageBitmapMutationsAndBackfill(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	check := func(want string) {
		t.Helper()
		ok, err := s.WithSearchAggregate(ctx, func(a *SearchAggregate) error {
			set, err := a.Column("canonical-package", "0", false)
			if err != nil {
				return err
			}
			nodes, err := a.Select(set, 10)
			if err != nil {
				return err
			}
			if len(nodes) != 1 || nodes[0].ID != want {
				t.Fatalf("owners %+v want %s", nodes, want)
			}
			return nil
		})
		if err != nil || !ok {
			t.Fatalf("supported %t err %v", ok, err)
		}
	}
	for _, id := range []string{"a", "z"} {
		if err := s.AddNode(ctx, &graph.Node{ID: id, Type: graph.NodePackage, Name: "p", FilePath: "p/" + id + ".go"}); err != nil {
			t.Fatal(err)
		}
	}
	check("a")
	if err := s.AddNode(ctx, &graph.Node{ID: "a", Type: graph.NodePackage, Name: "p", FilePath: "p/a.go", Properties: map[string]string{"summary_owner": "z"}}); err != nil {
		t.Fatal(err)
	}
	check("z")
	if err := backfillSearchPackages(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	check("z")
	if err := s.DeleteNode(ctx, "z"); err != nil {
		t.Fatal(err)
	}
	check("a")
	if err := s.AddNode(ctx, &graph.Node{ID: "z", Type: graph.NodePackage, Name: "p", FilePath: "p/z.go"}); err != nil {
		t.Fatal(err)
	}
	check("z")
	if err := s.DeleteNode(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	check("z")
}

func TestPackageGroupLayerMask(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if err := s.AddNode(ctx, &graph.Node{ID: id, Type: graph.NodePackage, Name: "old", FilePath: "p/" + id + ".go"}); err != nil {
			t.Fatal(err)
		}
	}
	f := layers.File{Blob: "blob", ParserVersion: "test", ConfigHash: "cfg"}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "branch", RepositoryID: "repo"}, Files: map[string]layers.File{"p/a.go": f}}
	if err := s.LayerStorage().Cache().Put(ctx, layers.CacheKey(m.Metadata, "p/a.go", f), &parsecache.Entry{FilePath: "p/a.go", Nodes: []*graph.Node{{ID: "a", Type: graph.NodePackage, Name: "new", FilePath: "p/a.go"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := layers.NewStore(s.LayerStorage()).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	view := s.View("branch", []string{"branch", "main"})
	for name, id := range map[string]string{"old": "b", "new": "a"} {
		got, err := view.PackageGroup(ctx, "p", name)
		if err != nil || len(got) != 1 || got[0].ID != id {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
	}
	ok, err := view.WithSearchAggregate(ctx, func(a *SearchAggregate) error {
		set, err := a.Column("canonical-package", "0", false)
		if err != nil {
			return err
		}
		nodes, err := a.Select(set, 10)
		if err != nil {
			return err
		}
		if len(nodes) != 2 || nodes[0].ID != "a" || nodes[1].ID != "b" {
			t.Fatalf("layer aggregate owners %+v", nodes)
		}
		return nil
	})
	if err != nil || !ok {
		t.Fatalf("supported=%t err=%v", ok, err)
	}
}

func TestPackageGroupsMatchPhysicalTypeQuery(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for _, id := range []string{"moved", "different-type"} {
		if err := s.AddNode(ctx, &graph.Node{ID: id, Type: graph.NodePackage, Name: "p", FilePath: "old/a.go"}); err != nil {
			t.Fatal(err)
		}
	}
	view := s.View("branch", []string{"branch", "main"})
	for _, n := range []*graph.Node{
		{ID: "moved", Type: graph.NodePackage, Name: "p", FilePath: "new/a.go"},
		{ID: "different-type", Type: graph.NodeFunction, Name: "Function", FilePath: "new/b.go"},
	} {
		if err := view.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	all, err := view.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodePackage})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"old", "new"} {
		var want []*graph.Node
		for _, n := range all {
			if filepath.Dir(n.FilePath) == dir && n.Name == "p" {
				want = append(want, n)
			}
		}
		got, err := view.PackageGroup(ctx, dir, "p")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %+v want %+v", dir, got, want)
		}
	}
}

func TestPackageGroupIndexedAndBackfilled(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for i := 0; i < 100; i++ {
		n := &graph.Node{ID: fmt.Sprint(i), Type: graph.NodePackage, Name: "main", FilePath: fmt.Sprintf("service%d/a.go", i)}
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	visits := 0
	observed := WithLookupObserver(ctx, func(string) { visits++ })
	got, err := s.PackageGroup(observed, "service2", "main")
	if err != nil || len(got) != 1 || got[0].ID != "2" {
		t.Fatalf("%v %v", got, err)
	}
	if visits > 2 {
		t.Fatalf("visited %d nodes for one package group", visits)
	}
	if err := s.db.Update(func(txn *badger.Txn) error {
		if err := txn.Delete([]byte(packageGroupSchemaKey)); err != nil {
			return err
		}
		return txn.Delete(fileIndexKey(lookupPrefix, "main", "package-group", packageGroupValue("service2", "main"), "2"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := backfillPackageGroups(s.db); err != nil {
		t.Fatal(err)
	}
	got, err = s.PackageGroup(ctx, "service2", "main")
	if err != nil || len(got) != 1 {
		t.Fatalf("backfilled %v %v", got, err)
	}
	if err := s.ReplaceFile(ctx, "service2/a.go", nil, nil); err != nil {
		t.Fatal(err)
	}
	got, err = s.PackageGroup(ctx, "service2", "main")
	if err != nil || len(got) != 0 {
		t.Fatalf("deleted %v %v", got, err)
	}
}
