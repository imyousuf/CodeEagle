package linker_test

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	. "github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestScopedServiceMembershipReplacesBackgroundProvenance(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, n := range []*graph.Node{{ID: "svc", Name: "p", Type: graph.NodeService}, {ID: "file", Name: "a.go", Type: graph.NodeFile, FilePath: "p/a.go"}, {ID: "other", Name: "b.go", Type: graph.NodeFile, FilePath: "p/b.go"}} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	id := graph.NewNodeID(string(graph.EdgeContains), "svc", "file")
	if err := s.ReplaceLinkedEdges(ctx, "p/a.go", []*graph.Edge{{ID: id, Type: graph.EdgeContains, SourceID: "svc", TargetID: "file", Properties: map[string]string{"linker_lane": "background"}}}); err != nil {
		t.Fatal(err)
	}
	if err := NewLinker(s, nil, nil, false).RunScoped(ctx, []string{"p/a.go"}); err != nil {
		t.Fatal(err)
	}
	es, err := s.GetEdges(ctx, "svc", graph.EdgeContains)
	if err != nil || len(es) != 1 {
		t.Fatalf("membership %v %v", es, err)
	}
	e := es[0]
	if e.ID != id || e.TargetID != "file" || e.Properties["owner_path"] != "p/a.go" || e.Properties["linker_lane"] != "foreground" {
		t.Fatalf("wrong membership/provenance: %+v", e)
	}
	// A parser file replacement deletes incoming service containment. Scoped
	// linking restores it immediately, without any background maintenance.
	if err := s.ReplaceFile(ctx, "p/a.go", []*graph.Node{{ID: "file", Name: "a.go", Type: graph.NodeFile, FilePath: "p/a.go"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := NewLinker(s, nil, nil, false).RunScoped(ctx, []string{"p/a.go"}); err != nil {
		t.Fatal(err)
	}
	es, err = s.GetEdges(ctx, "svc", graph.EdgeContains)
	if err != nil || len(es) != 1 || es[0].ID != id {
		t.Fatalf("replacement membership %v %v", es, err)
	}
}
