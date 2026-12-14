package search

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestQueryMatchCreditsEqualLegacy(t *testing.T) {
	terms := []string{"change", "changing", "handle", "handling", "config", "settings", "rebuild", "rebuilt", "auth", "authentication", "initialize", "init", "delete", "removing", "error", "errors", "class", "classes", "new", "adding", "abc", "abcdefghijkl"}
	c := newQueryCredits(terms)
	tokens := append(append([]string{}, terms...), "chang", "handl", "configuration", "erroneous", "abcde", "abcdefghijklmnop", "reindex", "changed", "removes")
	for _, token := range tokens {
		for i, term := range terms {
			want := countMatches([]string{token}, term)
			if got := c.credits(token)[i]; got != want {
				t.Fatalf("%s/%s got %g want %g", term, token, got, want)
			}
		}
	}
}

// Frozen pre-cache arithmetic: match every field against every query term.
func bm25LegacyOracle(hits []Hit, terms []string) map[string]float64 {
	out := map[string]float64{}
	docs := make([]struct {
		name, qual, doc, calls []string
		dl                     float64
	}, len(hits))
	var sum float64
	count := 0
	for i, h := range hits {
		if h.Node != nil {
			docs[i] = nodeFields(h.Node)
			sum += docs[i].dl
			count++
		}
	}
	if count == 0 {
		return out
	}
	avg := sum / float64(count)
	if avg == 0 {
		avg = 1
	}
	for _, term := range terms {
		tf := make([]float64, len(hits))
		df := 0
		for i, h := range hits {
			if h.Node == nil {
				continue
			}
			f := docs[i]
			tf[i] = 3*countMatches(f.name, term) + 2*countMatches(f.qual, term) + countMatches(f.doc, term) + .5*countMatches(f.calls, term)
			if tf[i] > 0 {
				df++
			}
		}
		if df == 0 {
			continue
		}
		idf := math.Log(1 + (float64(count)-float64(df)+.5)/(float64(df)+.5))
		for i, h := range hits {
			if h.Node == nil || tf[i] == 0 {
				continue
			}
			norm := 1 - bm25B + bm25B*docs[i].dl/avg
			sat := (tf[i] * (bm25K1 + 1)) / (tf[i] + bm25K1*norm)
			out[h.Node.ID] += idf * sat
		}
	}
	return out
}

func bm25LongQueryFixture() ([]Hit, []string) {
	var hits []Hit
	for i := 0; i < 2500; i++ {
		hits = append(hits, Hit{Node: &graph.Node{ID: fmt.Sprint(i), Name: fmt.Sprintf("HandleRequest%d", i), QualifiedName: "auth.Service.HandleRequest", Package: "authentication",
			FilePath:   fmt.Sprintf("services/service%d/handlers/request%d.go", i/100, i),
			DocComment: "Validate the request, initialize settings and create a new session. Return errors when authentication fails; retry rebuilding the cache after configuration changes.",
			Signature:  "func(ctx context.Context, request *Request) (*Response, error)",
			Properties: map[string]string{"unresolved_calls": "ValidateRequest,InitializeSession,RebuildCache,HandleError"}}})
	}
	return hits, QueryTerms("where does the service validate authentication requests and initialize settings before creating sessions or rebuilding the configuration cache after errors")
}

func TestBM25CachedScoresExactlyMatchLegacy(t *testing.T) {
	hits, terms := bm25LongQueryFixture()
	hits = append(hits, Hit{}, Hit{Node: &graph.Node{ID: "empty"}})
	want := bm25LegacyOracle(hits, terms)
	got := bm25Scores(hits, terms)
	if !reflect.DeepEqual(got, want) {
		t.Fatal("cached BM25 changed exact scores")
	}
}

func BenchmarkBM25LongQuery(b *testing.B) {
	hits, terms := bm25LongQueryFixture()
	b.Run("legacy", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			bm25LegacyOracle(hits, terms)
		}
	})
	b.Run("cached", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			bm25Scores(hits, terms)
		}
	})
}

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

func TestExactPinOutranksNormalizedIdentifierAndStemming(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	// Give the normalized snake_case match richer doc/path/vector signal than
	// the exact CamelCase symbol; the exact pin must still win in both Hybrid
	// and WithWhere modes.
	exact := &graph.Node{
		ID: "exact", Type: graph.NodeFunction, Name: "AutoSummarize",
		FilePath: "internal/other/a.go",
	}
	normalized := &graph.Node{
		ID: "norm", Type: graph.NodeFunction, Name: "auto_summarize",
		FilePath:   "internal/agents/auto_summarize.go",
		DocComment: "auto summarize agents configuration option for syncing summaries",
	}
	distractor := &graph.Node{
		ID: "dist", Type: graph.NodeFunction, Name: "SummarizeHelper",
		FilePath:   "internal/agents/summarize.go",
		DocComment: "summarize helper for agents",
	}
	for _, n := range []*graph.Node{normalized, distractor, exact} {
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}

	vecs := fixedVectors{hits: []Hit{
		{Node: normalized, Score: 0.99},
		{Node: distractor, Score: 0.90},
	}}
	q := "where is AutoSummarize agents configuration used"

	// 1. Standard Hybrid (rag path).
	res, err := Hybrid(ctx, store, vecs, q, HybridOptions{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Results) < 2 || res.Results[0].Node.ID != "exact" {
		t.Fatalf("Hybrid top = %v, want exact AutoSummarize first", hitIDs(res.Results))
	}

	// 2. Where path (rankWhere).
	wres, err := Hybrid(WithWhere(ctx), store, vecs, q, HybridOptions{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(wres.Results) < 2 || wres.Results[0].Node.ID != "exact" {
		t.Fatalf("WithWhere top = %v, want exact AutoSummarize first", hitIDs(wres.Results))
	}
	if wres.Results[0].Score <= wres.Results[1].Score {
		t.Fatalf("exact score %v did not strictly exceed next %v", wres.Results[0].Score, wres.Results[1].Score)
	}

	// 3. Reverse direction: querying snake_case when only CamelCase exists still finds it.
	store2, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store2.Close() })
	for _, n := range []*graph.Node{
		{ID: "camel", Type: graph.NodeStruct, Name: "AutoSummarize", FilePath: "internal/config/config.go"},
		{ID: "other", Type: graph.NodeFunction, Name: "LoadConfig", FilePath: "internal/config/load.go"},
	} {
		if err := store2.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	normRes, err := Hybrid(WithWhere(ctx), store2, fixedVectors{}, "what does `agents.auto_summarize` control", HybridOptions{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(normRes.Results) == 0 || normRes.Results[0].Node.ID != "camel" {
		t.Fatalf("cross-style top = %v, want AutoSummarize first", hitIDs(normRes.Results))
	}
}

func TestBacktickSingleWordIdentifiersAndTokenizedMatching(t *testing.T) {
	got := identifiers("Identify the `Format` interface, `sync` command, `worker` CLI, `.CodeEagle` dir, `all` prose, `decide.Judge`, `FilenameParser`, and `auto_summarize`")
	want := map[string]bool{"decide.Judge": true, "FilenameParser": true, "auto_summarize": true}
	if len(got) != len(want) {
		t.Fatalf("identifiers = %v, want %v", got, want)
	}
	for _, id := range got {
		if !want[id] {
			t.Errorf("unexpected identifier %q", id)
		}
	}

	// Stemming & silent-e & plural -ies & synonyms.
	for _, pair := range [][2]string{
		{"changing", "change"},
		{"changed", "changes"},
		{"embedded", "embedding"},
		{"entries", "entry"},
		{"indexes", "index"},
		{"handling", "handler"},
		{"handled", "route"},
	} {
		if !tokensMatch(pair[0], pair[1]) {
			t.Errorf("tokensMatch(%q, %q) = false, want true", pair[0], pair[1])
		}
	}
	// Substring false positives must not match in tokensMatch or countMatches.
	for _, pair := range [][2]string{
		{"mark", "benchmark"},
		{"mark", "markdown"},
		{"read", "thread"},
		{"id", "provider"},
	} {
		if tokensMatch(pair[0], pair[1]) {
			t.Errorf("tokensMatch(%q, %q) = true, want false", pair[0], pair[1])
		}
		if got := countMatches([]string{pair[1]}, pair[0]); got != 0 {
			t.Errorf("countMatches([%q], %q) = %v, want 0", pair[1], pair[0], got)
		}
	}
}

func TestWhereCrossServiceFlowAndTestsExpansion(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	// Cross-service flow: TS api_call --Consumes--> Python APIEndpoint <--Exposes-- Python handler --Calls--> billing service.
	nodes := []*graph.Node{
		{
			ID: "ep", Type: graph.NodeAPIEndpoint, Name: "POST /invoices",
			FilePath: "backend/routes/invoices.py", Language: "python",
			Properties: map[string]string{"path": "/invoices", "full_path": "/api/v1/invoices", "http_method": "POST", "handler": "create_invoice"},
		},
		{
			ID: "handler", Type: graph.NodeFunction, Name: "create_invoice",
			FilePath: "backend/routes/invoices.py", Language: "python",
			DocComment: "Handles invoice creation requests.",
		},
		{
			ID: "svc", Type: graph.NodeFunction, Name: "persist_ledger",
			FilePath: "backend/billing/ledger.py", Language: "python",
		},
		{
			ID: "apicall", Type: graph.NodeDependency, Name: "POST /api/v1/invoices",
			FilePath: "frontend/src/api/billingClient.ts", Language: "typescript",
			Properties: map[string]string{"kind": "api_call", "path": "/api/v1/invoices", "http_method": "POST"},
		},
		{
			ID: "srcfile", Type: graph.NodeFile, Name: "ledger.py",
			FilePath: "backend/billing/ledger.py", Language: "python",
		},
		{
			ID: "testfile", Type: graph.NodeTestFile, Name: "test_ledger.py",
			FilePath: "backend/tests/test_ledger.py", Language: "python",
		},
		{
			ID: "tsts", Type: graph.NodeTestFunction, Name: "it renders button",
			FilePath: "frontend/src/components/__tests__/Button.spec.tsx", Language: "typescript",
		},
	}
	for _, n := range nodes {
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []*graph.Edge{
		{ID: "e1", Type: graph.EdgeExposes, SourceID: "handler", TargetID: "ep"},
		{ID: "e2", Type: graph.EdgeConsumes, SourceID: "apicall", TargetID: "ep"},
		{ID: "e3", Type: graph.EdgeCalls, SourceID: "handler", TargetID: "svc"},
		{ID: "e4", Type: graph.EdgeTests, SourceID: "testfile", TargetID: "srcfile"},
	} {
		if err := store.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Cross-service flow query surfaces backend route, ledger, and frontend api_call.
	flowRes, err := Hybrid(WithWhere(ctx), store, fixedVectors{}, "trace the create_invoice endpoint flow end to end", HybridOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	flowFiles := map[string]bool{}
	for _, h := range flowRes.Results {
		flowFiles[h.Node.FilePath] = true
	}
	for _, want := range []string{"backend/routes/invoices.py", "backend/billing/ledger.py", "frontend/src/api/billingClient.ts"} {
		if !flowFiles[want] {
			t.Errorf("flow results missing %s; got %v", want, hitIDs(flowRes.Results))
		}
	}

	// 2. Test query follows file-level EdgeTests on NodeFile to find NodeTestFile.
	testRes, err := Hybrid(WithWhere(ctx), store, fixedVectors{}, "which tests cover persist_ledger", HybridOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	foundTestFile := false
	for _, h := range testRes.Results {
		if h.Node.ID == "testfile" {
			foundTestFile = true
			break
		}
	}
	if !foundTestFile {
		t.Fatalf("test query missed test_ledger.py via file EdgeTests; got %v", hitIDs(testRes.Results))
	}

	// 3. Multi-language test path detection and "outside tests" demotion.
	for _, p := range []string{
		"backend/tests/test_ledger.py",
		"backend/ledger_test.py",
		"frontend/src/components/__tests__/Button.spec.tsx",
		"frontend/src/api/client.test.ts",
		"java/src/test/UserServiceTest.java",
		"ruby/spec/user_spec.rb",
	} {
		if !isTestPath(p) {
			t.Errorf("isTestPath(%q) = false, want true", p)
		}
	}
	_, asksTests, skipsTests, _, _ := whereIntent("Which types implement Store outside tests?")
	if !skipsTests || asksTests {
		t.Fatalf("whereIntent('outside tests') = asksTests:%v skipsTests:%v, want false/true", asksTests, skipsTests)
	}
}

type countingStore struct {
	graph.Store
	getEdgesCalls int
	getNodeCalls  int
}

func (c *countingStore) GetEdges(ctx context.Context, nodeID string, edgeType graph.EdgeType) ([]*graph.Edge, error) {
	c.getEdgesCalls++
	return c.Store.GetEdges(ctx, nodeID, edgeType)
}

func (c *countingStore) GetNode(ctx context.Context, id string) (*graph.Node, error) {
	c.getNodeCalls++
	return c.Store.GetNode(ctx, id)
}

func TestWhereGraphExpansionIsBounded(t *testing.T) {
	ctx := context.Background()
	base, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { base.Close() })

	// Populate 200 matching nodes so an unbounded per-node GetEdges loop would
	// make hundreds of calls, whereas bounded top-k expansion stays O(1).
	for i := 0; i < 200; i++ {
		n := &graph.Node{
			ID:         fmt.Sprintf("n%03d", i),
			Type:       graph.NodeFunction,
			Name:       fmt.Sprintf("ProcessBillingEvent%d", i),
			FilePath:   fmt.Sprintf("pkg/p%03d/billing.go", i),
			DocComment: "process billing event flow pipeline",
		}
		if err := base.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}

	cs := &countingStore{Store: base}
	q := "trace process billing event flow"
	res := rankWhere(ctx, cs, q, &HybridResult{}, HybridOptions{Limit: 10}, identifiers(q), extraTerms(q), QueryTerms(q))
	if res == nil || len(res.Results) == 0 {
		t.Fatalf("rankWhere returned no results")
	}
	// At most 16 seeds * ~4 edge types = 64 calls, strictly O(1) vs N=200.
	if cs.getEdgesCalls == 0 || cs.getEdgesCalls > 80 {
		t.Fatalf("GetEdges called %d times on 200 matching nodes, want bounded 1..80", cs.getEdgesCalls)
	}
}

func TestWhereExpansionGatesTestFilesOnIntent(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	nodes := []*graph.Node{
		{ID: "reg", Type: graph.NodeMethod, Name: "ParserForFile", QualifiedName: "Registry.ParserForFile", FilePath: "internal/parser/registry.go", DocComment: "decides which parser handles a file path"},
		{ID: "manifest", Type: graph.NodeMethod, Name: "Filenames", FilePath: "internal/parser/manifest/parser.go", DocComment: "matches manifest files by exact filename"},
		{ID: "makefile", Type: graph.NodeMethod, Name: "Filenames", FilePath: "internal/parser/makefile/parser.go", DocComment: "matches Makefile by exact filename"},
		{ID: "e2e_sync", Type: graph.NodeMethod, Name: "sync", FilePath: "internal/e2e/views_test.go", DocComment: "helper sync"},
		{ID: "bench_sync", Type: graph.NodeMethod, Name: "sync", FilePath: "internal/bench/helpers_test.go", DocComment: "bench fixture sync"},
		{ID: "retry_test", Type: graph.NodeTestFunction, Name: "TestRetry", FilePath: "internal/indexer/retry_regression_test.go"},
	}
	for _, n := range nodes {
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []*graph.Edge{
		{ID: "e1", Type: graph.EdgeCalls, SourceID: "e2e_sync", TargetID: "reg"},
		{ID: "e2", Type: graph.EdgeCalls, SourceID: "bench_sync", TargetID: "reg"},
		{ID: "e3", Type: graph.EdgeCalls, SourceID: "retry_test", TargetID: "reg"},
	} {
		if err := store.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	q := "How does `Registry.ParserForFile` decide which parser matches by exact filename for `sync`?"
	res, err := Hybrid(WithWhere(ctx), store, fixedVectors{}, q, HybridOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for i, h := range res.Results {
		if i < 3 && isTestNode(h.Node) {
			t.Fatalf("non-test query ranked test file %s at position %d (all: %v)", h.Node.FilePath, i, hitIDs(res.Results))
		}
	}
	if len(res.Results) < 3 {
		t.Fatalf("too few results: %v", hitIDs(res.Results))
	}
	for _, h := range res.Results {
		if h.Node.ID == "retry_test" {
			t.Fatalf("non-test query expanded to unrelated test node retry_test: %v", hitIDs(res.Results))
		}
	}
}

func TestWhereExpandedNeighborStaysBelowSeedAndDownweightsHubTests(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	seed := &graph.Node{
		ID: "store", Type: graph.NodeMethod, Name: "rebuildLocked",
		FilePath:   "pkg/kit/vectorstore/store.go",
		DocComment: "rebuildLocked defends against HNSW delete crashes and rebuilds the graph without re-embedding",
	}
	focusedTest := &graph.Node{
		ID: "focused", Type: graph.NodeTestFunction, Name: "TestRebuildAfterSaveLoad",
		FilePath: "pkg/kit/vectorstore/rebuild_test.go",
	}
	hubTest := &graph.Node{
		ID: "hub", Type: graph.NodeTestFunction, Name: "TestEverythingViews",
		FilePath: "internal/e2e/views_test.go",
	}
	for _, n := range []*graph.Node{seed, focusedTest, hubTest} {
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	// Give the hub test high outgoing fan-out across 12 unrelated targets.
	for i := 0; i < 12; i++ {
		tNode := &graph.Node{
			ID: fmt.Sprintf("other%d", i), Type: graph.NodeFunction,
			Name: fmt.Sprintf("OtherOp%d", i), FilePath: fmt.Sprintf("internal/pkg%d/op.go", i),
		}
		if err := store.AddNode(ctx, tNode); err != nil {
			t.Fatal(err)
		}
		if err := store.AddEdge(ctx, &graph.Edge{
			ID: fmt.Sprintf("he%d", i), Type: graph.EdgeCalls, SourceID: "hub", TargetID: tNode.ID,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Both tests call the seed, and hub also has an EdgeTests edge.
	for _, e := range []*graph.Edge{
		{ID: "c1", Type: graph.EdgeCalls, SourceID: "focused", TargetID: "store"},
		{ID: "c2", Type: graph.EdgeCalls, SourceID: "hub", TargetID: "store"},
		{ID: "t1", Type: graph.EdgeTests, SourceID: "hub", TargetID: "store"},
	} {
		if err := store.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	q := "Where does the vector store defend against HNSW delete crashes and rebuild the graph, and which test covers it?"
	res, err := Hybrid(WithWhere(ctx), store, fixedVectors{}, q, HybridOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	pos := map[string]int{}
	score := map[string]float64{}
	for i, h := range res.Results {
		pos[h.Node.ID] = i
		score[h.Node.ID] = h.Score
	}
	pSeed, okSeed := pos["store"]
	pFocused, okFocused := pos["focused"]
	pHub, okHub := pos["hub"]
	if !okSeed || !okFocused {
		t.Fatalf("missing seed or focused test in results: %v", hitIDs(res.Results))
	}
	if okHub && pHub < pSeed {
		t.Fatalf("expanded hub test (pos %d, score %.3f) outranked its production seed (pos %d, score %.3f): %v",
			pHub, score["hub"], pSeed, score["store"], hitIDs(res.Results))
	}
	if okHub && pFocused > pHub {
		t.Fatalf("hub test (pos %d, score %.3f) outranked focused same-dir unit test (pos %d, score %.3f): %v",
			pHub, score["hub"], pFocused, score["focused"], hitIDs(res.Results))
	}
}

func TestWhereImplementorsStayAboveExpansion(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	nodes := []*graph.Node{
		{ID: "iface", Type: graph.NodeInterface, Name: "Format", FilePath: "internal/transcript/formats.go", DocComment: "Format describes a meeting transcript file layout"},
		{ID: "impl1", Type: graph.NodeStruct, Name: "tomoeFormat", FilePath: "internal/transcript/format_tomoe.go"},
		{ID: "impl2", Type: graph.NodeStruct, Name: "vttFormat", FilePath: "internal/transcript/format_captions.go"},
		{ID: "caller", Type: graph.NodeFunction, Name: "writeBrief", FilePath: "internal/relations/brief_writer.go"},
		{ID: "sametest", Type: graph.NodeTestFunction, Name: "TestBreadthGolden", FilePath: "internal/transcript/find_breadth_golden_test.go"},
		{ID: "othertest", Type: graph.NodeTestFunction, Name: "TestViews", FilePath: "internal/e2e/views_test.go"},
	}
	for _, n := range nodes {
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []*graph.Edge{
		{ID: "i1", Type: graph.EdgeImplements, SourceID: "impl1", TargetID: "iface"},
		{ID: "i2", Type: graph.EdgeImplements, SourceID: "impl2", TargetID: "iface"},
		{ID: "c1", Type: graph.EdgeCalls, SourceID: "caller", TargetID: "iface"},
		{ID: "c2", Type: graph.EdgeCalls, SourceID: "sametest", TargetID: "iface"},
		{ID: "c3", Type: graph.EdgeCalls, SourceID: "othertest", TargetID: "iface"},
	} {
		if err := store.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	q := "Identify the `Format` interface for meeting transcript layouts and every type that implements it"
	res, err := Hybrid(WithWhere(ctx), store, fixedVectors{}, q, HybridOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	pos := map[string]int{}
	for i, h := range res.Results {
		pos[h.Node.ID] = i
	}
	for _, implID := range []string{"impl1", "impl2"} {
		pi, ok := pos[implID]
		if !ok {
			t.Fatalf("implementor %s missing from results: %v", implID, hitIDs(res.Results))
		}
		if pc, okC := pos["caller"]; okC && pc < pi {
			t.Fatalf("expanded caller (pos %d) outranked implementor %s (pos %d): %v", pc, implID, pi, hitIDs(res.Results))
		}
		if pt, okT := pos["sametest"]; okT && pt < pi {
			t.Fatalf("same-dir test (pos %d) outranked implementor %s (pos %d): %v", pt, implID, pi, hitIDs(res.Results))
		}
	}
	if _, ok := pos["othertest"]; ok {
		t.Fatalf("non-test implementors query expanded to unrelated test file: %v", hitIDs(res.Results))
	}
}

func TestWhereMixedCodeAndTestQueryBalancesTopTen(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	root := filepath.Join("..", "..")
	var rels []string
	for _, dir := range []string{"pkg/kit/vectorstore", "internal/vectorstore"} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
				rels = append(rels, filepath.ToSlash(filepath.Join(dir, e.Name())))
			}
		}
	}
	rels = append(rels, "internal/graph/embedded/prune_test.go", "internal/graph/embedded/prune.go")

	nodes := parseRealFiles(t, root, rels)
	var addLockedID, rebuildLockedID, indexChangesID string
	for _, n := range nodes {
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		switch {
		case n.FilePath == "pkg/kit/vectorstore/store.go" && n.Name == "addLocked":
			addLockedID = n.ID
		case n.FilePath == "pkg/kit/vectorstore/store.go" && n.Name == "rebuildLocked":
			rebuildLockedID = n.ID
		case n.FilePath == "pkg/kit/vectorstore/update.go" && n.Name == "indexChanges":
			indexChangesID = n.ID
		}
	}
	if addLockedID != "" && rebuildLockedID != "" && indexChangesID != "" {
		for _, e := range []*graph.Edge{
			{ID: "ec1", Type: graph.EdgeCalls, SourceID: addLockedID, TargetID: rebuildLockedID},
			{ID: "ec2", Type: graph.EdgeCalls, SourceID: indexChangesID, TargetID: addLockedID},
		} {
			if err := store.AddEdge(ctx, e); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Mixed code + test query: asks where code defends against HNSW delete crashes,
	// how it rebuilds without re-embedding, and which test covers save/load.
	q := "The vector index uses an HNSW library whose Delete leaves dangling neighbour links. Where does the vector store defend against the resulting crashes in search and add, how does it rebuild the graph without re-embedding, and which test covers re-embedding after a save and load?"
	res, err := Hybrid(WithWhere(ctx), store, fixedVectors{}, q, HybridOptions{Limit: 40})
	if err != nil {
		t.Fatal(err)
	}

	// Collect the top 10 distinct files (same window recall@10 and `where` read).
	var top10 []string
	seen := map[string]bool{}
	testCount := 0
	for _, h := range res.Results {
		if h.Node == nil || h.Node.FilePath == "" || seen[h.Node.FilePath] {
			continue
		}
		seen[h.Node.FilePath] = true
		top10 = append(top10, h.Node.FilePath)
		if isTestPath(h.Node.FilePath) {
			testCount++
		}
		if len(top10) == 10 {
			break
		}
	}
	t.Logf("top 10 files (tests=%d): %v", testCount, top10)
	if testCount > 5 {
		t.Fatalf("mixed code+test query let tests take %d/10 slots: %v", testCount, top10)
	}
	inTop10 := map[string]bool{}
	for _, f := range top10 {
		inTop10[f] = true
	}
	for _, want := range []string{
		"pkg/kit/vectorstore/store.go",
		"pkg/kit/vectorstore/update.go",
		"pkg/kit/vectorstore/rebuild_test.go",
		"internal/vectorstore/rebuild_ext_test.go",
	} {
		if !inTop10[want] {
			t.Errorf("missing expected file %s in top 10: %v", want, top10)
		}
	}

	// Pure test query must NOT be capped at 5 tests.
	pureQ := "Which golden or characterization tests pin vector index format and embedded text?"
	pureRes, err := Hybrid(WithWhere(ctx), store, fixedVectors{}, pureQ, HybridOptions{Limit: 40})
	if err != nil {
		t.Fatal(err)
	}
	pureTests := 0
	pureSeen := map[string]bool{}
	for _, h := range pureRes.Results {
		if h.Node == nil || h.Node.FilePath == "" || pureSeen[h.Node.FilePath] {
			continue
		}
		pureSeen[h.Node.FilePath] = true
		if isTestPath(h.Node.FilePath) {
			pureTests++
		}
		if len(pureSeen) == 10 {
			break
		}
	}
	if pureTests < 6 {
		t.Errorf("pure test query got only %d/10 test files (should not be capped at 5)", pureTests)
	}
}

func TestQueryAsksCodeWithTests(t *testing.T) {
	cases := []struct {
		query string
		want  bool
	}{
		{"The vector index uses HNSW. Where does the vector store defend against crashes, how does it rebuild, and which test covers save and load?", true},
		{"How does the worker avoid a runaway loop? Where is the guard implemented, and what test pins it?", true},
		{"Which types implement the `graph.Store` interface, and which test files run it?", true},
		{"List every call site of `gitutil.ResolveIdentity`, including calls from other packages and from tests.", true},
		{"Which golden or characterization tests pin CodeEagle's behaviour while internals move?", false},
		{"Which tests cover the multi-project worker's scheduling and attribution rules?", false},
		{"Which tests exercise the linker's call-linking phase (`linkCalls` in `internal/linker`)?", false},
		{"Which tests cover the sync pipeline stages and Store implementation?", false},
		{"Where are the tests for worker scheduling?", false},
		{"Which non-test code calls `search.Hybrid`?", false},
		{"Where is the parser registry populated?", false},
	}
	for _, tc := range cases {
		if got := QueryAsksCodeWithTests(tc.query); got != tc.want {
			t.Errorf("QueryAsksCodeWithTests(%q) = %v, want %v", tc.query, got, tc.want)
		}
	}
}

func hitIDs(hits []Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		if h.Node != nil {
			out = append(out, h.Node.ID)
		}
	}
	return out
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

// A test that calls the named function is one of its callers, so a "callers of"
// question keeps it in the results even though it does not ask for tests.
func TestWhereCallersQuestionKeepsTestCallers(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	nodes := []*graph.Node{
		{ID: "def", Type: graph.NodeFunction, Name: "DetectDefaultBranch", QualifiedName: "gitutil.DetectDefaultBranch", FilePath: "internal/gitutil/branch.go"},
		{ID: "prod", Type: graph.NodeFunction, Name: "openStore", FilePath: "internal/cli/store_helper.go", Properties: map[string]string{"unresolved_calls": "DetectDefaultBranch"}},
		{ID: "test", Type: graph.NodeTestFunction, Name: "TestDetectDefaultBranch", FilePath: "internal/gitutil/branch_test.go", Properties: map[string]string{"unresolved_calls": "DetectDefaultBranch"}},
	}
	for i := 0; i < 12; i++ {
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("noise%d", i), Type: graph.NodeFunction, Name: fmt.Sprintf("branchHelper%d", i), FilePath: fmt.Sprintf("internal/noise/branch%d.go", i), DocComment: "callers detect the default branch; DetectDefaultBranch default branch detection callers"})
	}
	for _, n := range nodes {
		if err := store.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	q := "What are the callers of `DetectDefaultBranch`?"
	res, err := Hybrid(WithWhere(ctx), store, fixedVectors{}, q, HybridOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	pos := map[string]int{}
	for i, h := range res.Results {
		pos[h.Node.ID] = i
	}
	tp, ok := pos["test"]
	if !ok {
		t.Fatalf("test caller missing from callers question: %v", hitIDs(res.Results))
	}
	for i := 0; i < 12; i++ {
		if p, ok := pos[fmt.Sprintf("noise%d", i)]; ok && p < tp {
			t.Fatalf("unrelated noise%d ranked above the test caller: %v", i, hitIDs(res.Results))
		}
	}
}
