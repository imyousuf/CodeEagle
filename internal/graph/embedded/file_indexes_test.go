package embedded

import (
	"bytes"
	"context"
	"reflect"
	"testing"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestReferencesSurviveExportAndNodeDeletion(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	n := &graph.Node{ID: "n", Name: "A::B", Type: graph.NodeFunction, FilePath: "a.go", Properties: map[string]string{"unresolved_calls": "C::D"}}
	if err := s.AddNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	n.Properties = nil
	if err := s.UpdateNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	if err := s.Export(ctx, &data); err != nil {
		t.Fatal(err)
	}
	restored := newTestStore(t)
	if err := restored.Import(ctx, &data); err != nil {
		t.Fatal(err)
	}
	refs, err := restored.ReferencesTo(ctx, "C::D")
	if err != nil || len(refs) != 1 {
		t.Fatalf("roundtrip refs: %+v %v", refs, err)
	}
	if err := restored.DeleteNode(ctx, "n"); err != nil {
		t.Fatal(err)
	}
	refs, err = restored.ReferencesTo(ctx, "C::D")
	if err != nil || len(refs) != 0 {
		t.Fatalf("deleted refs: %+v %v", refs, err)
	}
}

func TestEdgeOwnerMovesAndDeletes(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.AddNode(ctx, &graph.Node{ID: "a", FilePath: "a.go"}); err != nil {
		t.Fatal(err)
	}
	e := &graph.Edge{ID: "edge", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls}
	if err := s.AddEdge(ctx, e); err != nil {
		t.Fatal(err)
	}
	es, err := s.OwnedEdges(ctx, "a.go")
	if err != nil || len(es) != 1 {
		t.Fatalf("inferred owner: %+v %v", es, err)
	}
	e.Properties = map[string]string{"owner_path": "b.go"}
	if err := s.AddEdge(ctx, e); err != nil {
		t.Fatal(err)
	}
	es, err = s.OwnedEdges(ctx, "a.go")
	if err != nil || len(es) != 0 {
		t.Fatalf("stale owner: %+v %v", es, err)
	}
	if err := s.DeleteEdge(ctx, "edge"); err != nil {
		t.Fatal(err)
	}
	es, err = s.OwnedEdges(ctx, "b.go")
	if err != nil || len(es) != 0 {
		t.Fatalf("deleted owner: %+v %v", es, err)
	}
}

func TestFileIndexesReplacement(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	n := &graph.Node{ID: "caller", Name: "Run", QualifiedName: "space::Class::Run", Type: graph.NodeMethod, FilePath: "src/a::b.go", Properties: map[string]string{"unresolved_calls": "space::Target,Other"}}
	e := &graph.Edge{ID: "edge", SourceID: "caller", TargetID: "external", Type: graph.EdgeCalls}
	if err := s.ReplaceFile(ctx, n.FilePath, []*graph.Node{n}, []*graph.Edge{e}); err != nil {
		t.Fatal(err)
	}
	refs, err := s.ReferencesTo(ctx, "space::Target")
	if err != nil || len(refs) != 1 || refs[0].FilePath != n.FilePath {
		t.Fatalf("refs: %+v %v", refs, err)
	}
	syms, err := s.SymbolsNamed(ctx, n.QualifiedName)
	if err != nil || len(syms) != 1 || syms[0].NodeID != n.ID {
		t.Fatalf("symbols: %+v %v", syms, err)
	}
	owned, err := s.OwnedEdges(ctx, n.FilePath)
	if err != nil || len(owned) != 1 || owned[0].Properties["owner_path"] != n.FilePath {
		t.Fatalf("owners: %+v %v", owned, err)
	}
	if e.Properties != nil {
		t.Fatal("ReplaceFile mutated caller's edge")
	}
	// Linker removes the transient property. Persisted references must survive.
	n.Properties = nil
	if err := s.UpdateNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	after, err := s.ReferencesTo(ctx, "space::Target")
	if err != nil || !reflect.DeepEqual(after, refs) {
		t.Fatalf("refs lost after linker: %+v %v", after, err)
	}
	n.QualifiedName = "space::New"
	n.Properties = map[string]string{"unresolved_calls": "Fresh"}
	if err := s.ReplaceFile(ctx, n.FilePath, []*graph.Node{n}, nil); err != nil {
		t.Fatal(err)
	}
	old, err := s.ReferencesTo(ctx, "space::Target")
	if err != nil || len(old) != 0 {
		t.Fatalf("stale refs: %+v %v", old, err)
	}
	syms, err = s.SymbolsNamed(ctx, "space::Class::Run")
	if err != nil || len(syms) != 0 {
		t.Fatalf("stale symbols: %+v %v", syms, err)
	}
	owned, err = s.OwnedEdges(ctx, n.FilePath)
	if err != nil || len(owned) != 0 {
		t.Fatalf("stale owners: %+v %v", owned, err)
	}
	if err := s.DeleteByFile(ctx, n.FilePath); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.ReferencesTo(ctx, "Fresh")
	if err != nil || len(fresh) != 0 {
		t.Fatalf("deleted refs: %+v %v", fresh, err)
	}
}

func TestOwnedEdgesWithoutFileEndpoints(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	edge := &graph.Edge{ID: "owned", SourceID: "package1", TargetID: "package2", Type: graph.EdgeImports, Properties: map[string]string{"owner_path": "imports.go"}}
	if err := s.AddEdge(ctx, edge); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceFile(ctx, "imports.go", nil, nil); err != nil {
		t.Fatal(err)
	}
	es, err := s.GetEdges(ctx, "package1", "")
	if err != nil || len(es) != 0 {
		t.Fatalf("owner-only edge survived: %+v %v", es, err)
	}
}

func TestFileIndexesScopeIsolation(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	n := &graph.Node{ID: "n", Name: "A::B", QualifiedName: "A::B", FilePath: "file.go", Type: graph.NodeFunction, Properties: map[string]string{"unresolved_calls": "C::D"}}
	if err := s.ReplaceFile(ctx, "file.go", []*graph.Node{n}, nil); err != nil {
		t.Fatal(err)
	}
	b := s.View("branch", []string{"branch", s.writeBranch})
	// Dependency-index reads intentionally use the write scope, not fallback.
	refs, err := b.ReferencesTo(ctx, "C::D")
	if err != nil || len(refs) != 0 {
		t.Fatalf("scope leak: %+v %v", refs, err)
	}
	if err := b.ReplaceFile(ctx, "file.go", []*graph.Node{n}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteByBranch("branch"); err != nil {
		t.Fatal(err)
	}
	refs, err = b.ReferencesTo(ctx, "C::D")
	if err != nil || len(refs) != 0 {
		t.Fatalf("deleted scope retained indexes: %+v %v", refs, err)
	}
	refs, err = s.ReferencesTo(ctx, "C::D")
	if err != nil || len(refs) != 1 {
		t.Fatalf("main changed: %+v %v", refs, err)
	}
}
