package layers_test

import (
	"context"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestSharedParserNodes(t *testing.T) {
	ctx := context.Background()
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	for _, typ := range []graph.NodeType{graph.NodeDirectory, graph.NodePackage, graph.NodeYear, graph.NodeMonth, graph.NodeDate, graph.NodeTopic, graph.NodeService} {
		t.Run(string(typ), func(t *testing.T) {
			m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{}}
			for _, path := range []string{"docs/a.txt", "docs/b.txt"} {
				f := layers.File{Blob: string(typ), ParserVersion: "test", ConfigHash: "config"}
				m.Files[path] = f
				err := g.LayerStorage().Cache().Put(ctx, layers.CacheKey(m.Metadata, path, f), &parsecache.Entry{Nodes: []*graph.Node{{ID: "shared", Type: typ, Name: "shared", Properties: map[string]string{"contributor": path}}}})
				if err != nil {
					t.Fatal(err)
				}
			}
			i, err := layers.BuildIndex(ctx, g.LayerStorage().Cache(), m)
			if err != nil {
				t.Fatal(err)
			}
			if len(i.Nodes()) != 1 || i.Node("shared").Properties["contributor"] != "docs/a.txt" {
				t.Fatalf("non-deterministic merge: %+v", i.Nodes())
			}
			m.Files["docs/a.txt"] = layers.File{Deleted: true}
			i, err = layers.BuildIndex(ctx, g.LayerStorage().Cache(), m)
			if err != nil || len(i.Nodes()) != 1 {
				t.Fatalf("survivor lost: %v %v", i, err)
			}
		})
	}
}
