package search

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestIdentifiersAndSynonyms(t *testing.T) {
	if got := identifiers("Where is the vector index rebuilt"); len(got) != 0 {
		t.Errorf("prose was treated as identifiers: %v", got)
	}
	if got := identifiers("kitgolden/docs/adr-001-cache.md"); len(got) != 0 {
		t.Errorf("a file name was treated as an identifier: %v", got)
	}
	got := identifiers("who calls `search.Hybrid` and NeedsReindex or sync_vector")
	want := map[string]bool{"search.Hybrid": true, "NeedsReindex": true, "sync_vector": true}
	if len(got) != len(want) {
		t.Fatalf("identifiers = %v", got)
	}
	for _, id := range got {
		if !want[id] {
			t.Errorf("unexpected identifier %q", id)
		}
	}
	extras := extraTerms("where is the vector index rebuilt when the embedding model changes")
	joined := " " + strings.Join(extras, " ") + " "
	if !strings.Contains(joined, " reindex ") || !strings.Contains(joined, " rebuild ") {
		t.Errorf("extras = %v, want reindex and rebuild", extras)
	}
	for _, banned := range []string{"embed", "change", "entrie"} {
		if strings.Contains(joined, " "+banned+" ") {
			t.Errorf("extras = %v, stem %q must not be a search term", extras, banned)
		}
	}
	if got := extraTerms("re-index the vectors"); !strings.Contains(" "+strings.Join(got, " ")+" ", " rebuild ") {
		t.Errorf("re-index extras = %v, want the rebuild group", got)
	}
}

type fixedVectors struct{ hits []Hit }

func (f fixedVectors) Search(context.Context, string, int) ([]Hit, error) { return f.hits, nil }
func (fixedVectors) StaleInLastSearch() int                               { return 0 }

func TestRebuiltQuerySurfacesReindexSymbols(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	// Symbols and doc comments come from the files on disk. syncVectorIndexContext
	// has no doc comment of its own; a stand-in comment must not be what ranks it.
	root := filepath.Clean(filepath.Join("..", ".."))
	parsed := parseRealFiles(t, root, []string{
		"pkg/kit/vectorstore/store.go",
		"internal/cli/vector_helper.go",
		"internal/embedding/embedding.go",
		"internal/vectorstore/cache.go",
		"internal/config/config.go",
	})
	var needs, sync *graph.Node
	for _, n := range parsed {
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		switch n.Name {
		case "NeedsReindex":
			needs = n
		case "syncVectorIndexContext":
			sync = n
		}
	}
	if needs == nil || sync == nil {
		t.Fatal("real NeedsReindex or syncVectorIndexContext was not parsed")
	}
	if !strings.Contains(needs.DocComment, "rebuilt") {
		t.Fatalf("NeedsReindex doc = %q, want the real comment", needs.DocComment)
	}
	if strings.TrimSpace(sync.DocComment) != "" {
		t.Fatalf("syncVectorIndexContext doc = %q, the real function has none", sync.DocComment)
	}
	// Vectors prefer symbols that merely mention embedding, cache or change.
	// A name like EmbedChange used to take the +1 pin because extraTerms
	// treated the stems "embed" and "change" as identifier anchors.
	crowd := &graph.Node{ID: "crowd", Type: graph.NodeFunction, Name: "EmbedChange", FilePath: "internal/embedding/crowd.go", DocComment: "embedding change helper"}
	if err := store.AddNode(ctx, crowd); err != nil {
		t.Fatal(err)
	}
	vecs := fixedVectors{hits: append([]Hit{{Node: crowd, Score: 0.99}}, stemDistractors(parsed, 8)...)}
	if len(vecs.hits) < 4 {
		t.Fatalf("only %d distractors from the real files", len(vecs.hits))
	}
	for _, q := range []string{
		"where is the vector index rebuilt when the embedding model changes",
		"Where does CodeEagle decide to rebuild the vector index because the embedding provider, model or embedded text changed, and where does a sync act on that decision?",
	} {
		res, err := Hybrid(ctx, store, vecs, q, HybridOptions{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		top := 5
		if len(res.Results) < top {
			top = len(res.Results)
		}
		found := false
		for _, h := range res.Results[:top] {
			if h.Node.Name == "NeedsReindex" || h.Node.Name == "syncVectorIndexContext" {
				found = true
			}
		}
		if !found {
			var names []string
			for _, h := range res.Results {
				names = append(names, h.Node.Name)
			}
			t.Errorf("%q top results = %v, want NeedsReindex or syncVectorIndexContext in the top 5", q, names)
		}
	}
}

func TestDiversityKeepsTwoHitsPerFile(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	var hits []Hit
	for i, name := range []string{"AlphaOne", "BetaTwo", "GammaThree", "DeltaFour", "EpsilonFive"} {
		n := &graph.Node{ID: name, Type: graph.NodeFunction, Name: name, FilePath: "internal/cli/same.go"}
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		hits = append(hits, Hit{Node: n, Score: 0.9 - float64(i)*0.01})
	}
	res, err := Hybrid(ctx, store, fixedVectors{hits: hits}, "helper config in internal cli", HybridOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, h := range res.Results {
		if h.Node.FilePath == "internal/cli/same.go" {
			n++
		}
	}
	if n > 2 {
		t.Errorf("%d hits in one file, want at most 2", n)
	}
}

func TestPathPriorPrefersTheMatchingDirectory(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	match := &graph.Node{ID: "in", Type: graph.NodeFunction, Name: "Helper", FilePath: "internal/vectorstore/helper.go"}
	other := &graph.Node{ID: "out", Type: graph.NodeFunction, Name: "Helper", FilePath: "internal/other/helper.go"}
	for _, n := range []*graph.Node{other, match} {
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Hybrid(ctx, store, fixedVectors{hits: []Hit{{Node: other, Score: 0.8}, {Node: match, Score: 0.8}}}, "vector store helper config", HybridOptions{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Results) == 0 || res.Results[0].Node.ID != "in" {
		var ids []string
		for _, h := range res.Results {
			ids = append(ids, h.Node.ID)
		}
		t.Errorf("top = %v, want the vectorstore helper first", ids)
	}
}

func TestExactIdentifierIsPinnedFirst(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	exact := &graph.Node{ID: "exact", Type: graph.NodeFunction, Name: "DetectDefaultBranch", FilePath: "internal/gitutil/branch.go"}
	other := &graph.Node{ID: "other", Type: graph.NodeFunction, Name: "ParseConfig", FilePath: "internal/config/config.go"}
	for _, n := range []*graph.Node{exact, other} {
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Hybrid(ctx, store, fixedVectors{hits: []Hit{{Node: other, Score: 0.99}}}, "where is DetectDefaultBranch", HybridOptions{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Results) == 0 || res.Results[0].Node.Name != "DetectDefaultBranch" {
		t.Fatalf("top = %+v, want DetectDefaultBranch pinned", res.Results)
	}
}

func parseRealFiles(t *testing.T, root string, rels []string) []*graph.Node {
	t.Helper()
	p := golang.NewParser()
	var out []*graph.Node
	seen := map[string]bool{}
	for _, rel := range rels {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		res, err := p.ParseFile(rel, b)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range res.Nodes {
			if n == nil || n.ID == "" || seen[n.ID] {
				continue
			}
			seen[n.ID] = true
			out = append(out, n)
		}
	}
	return out
}

func stemDistractors(nodes []*graph.Node, n int) []Hit {
	var hits []Hit
	for _, node := range nodes {
		if node == nil || node.Name == "NeedsReindex" || node.Name == "syncVectorIndexContext" {
			continue
		}
		switch node.Type {
		case graph.NodeFile, graph.NodeTestFile, graph.NodePackage:
			continue
		}
		name := node.Name
		if !strings.Contains(name, "Embed") && !strings.Contains(name, "Change") && !strings.Contains(name, "Cache") && !strings.Contains(name, "Index") && !strings.Contains(name, "Query") {
			continue
		}
		hits = append(hits, Hit{Node: node, Score: 0.97 - float64(len(hits))*0.01})
		if len(hits) == n {
			break
		}
	}
	return hits
}
