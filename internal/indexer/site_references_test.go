package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestNonGitIndexFilePersistsSiteReferences(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "caller.go")
	if err := os.WriteFile(path, []byte("package p\nimport d \"example.org/dep\"\nfunc Caller(x *d.T){x.M(); x.M()}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := embedded.NewBranchStore(t.TempDir(), "default", []string{"default"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	idx := NewIndexer(IndexerConfig{GraphStore: store, ParserRegistry: registry, RepoRoots: []string{root}, Logger: func(string, ...any) {}})
	if err = idx.IndexFile(ctx, path); err != nil {
		t.Fatal(err)
	}
	refs, err := store.ReferencesTo(ctx, "M")
	if err != nil || len(refs) != 2 {
		t.Fatalf("site rows: %+v %v", refs, err)
	}
	if refs[0].Col == refs[1].Col {
		t.Fatal("same-line sites collapsed")
	}
	for _, r := range refs {
		if r.Line != 3 || r.Qual != "x" || r.QualKind != "param" || r.ImportPath != "example.org/dep" || r.RecvType != "*d.T" {
			t.Fatalf("lost metadata: %+v", r)
		}
		node, e := store.GetNode(ctx, r.NodeID)
		if e != nil {
			t.Fatal(e)
		}
		if _, ok := node.Properties["call_sites"]; ok {
			t.Fatal("site evidence persisted on graph node")
		}
	}
	nodes, err := store.QueryNodes(ctx, graph.NodeFilter{FilePath: refs[0].FilePath})
	if err != nil || len(nodes) == 0 {
		t.Fatalf("missing graph nodes: %v", err)
	}
	if err = store.DeleteByFile(ctx, refs[0].FilePath); err != nil {
		t.Fatal(err)
	}
	refs, err = store.ReferencesTo(ctx, "M")
	if err != nil || len(refs) != 0 {
		t.Fatalf("deleted file left references: %+v %v", refs, err)
	}
}
