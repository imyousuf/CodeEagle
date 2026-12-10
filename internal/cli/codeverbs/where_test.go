package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestWhereTextAndJSON(t *testing.T) {
	ctx := context.Background()
	store := whereStore(t)
	mustAdd(t, store, &graph.Node{
		ID: "exact", Type: graph.NodeFunction, Name: "DetectDefaultBranch",
		FilePath: "internal/gitutil/branch.go", Line: 40,
		DocComment: "DetectDefaultBranch reports the repository's default branch.\nThe rest is not printed.",
	})
	v, ok := Lookup("where")
	if !ok {
		t.Fatal("where is not registered")
	}
	raw, err := v.Handle(ctx, store, mustJSON(t, WhereRequest{Question: "where is DetectDefaultBranch"}))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := renderWhere(&buf, raw, false); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	want, err := os.ReadFile(filepath.Join("testdata", "where", "detect.golden"))
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("text:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "exact") || strings.Contains(got, "The rest") {
		t.Fatalf("text leaked the id or a later doc line:\n%s", got)
	}
	buf.Reset()
	if err := renderWhere(&buf, raw, true); err != nil {
		t.Fatal(err)
	}
	var parsed WhereResult
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Method != "where" || parsed.Query != "where is DetectDefaultBranch" || len(parsed.Hits) != 1 || parsed.Hits[0].ID != "exact" {
		t.Fatalf("json: %+v", parsed)
	}
}

func TestWhereKeepsTwoHitsPerFile(t *testing.T) {
	ctx := context.Background()
	store := whereStore(t)
	for i, name := range []string{"HelperOne", "HelperTwo", "HelperThree", "HelperFour"} {
		mustAdd(t, store, &graph.Node{
			ID: name, Type: graph.NodeFunction, Name: name,
			FilePath: "internal/cli/same.go", Line: i + 1, DocComment: "helper " + name,
		})
	}
	v, _ := Lookup("where")
	raw, err := v.Handle(ctx, store, mustJSON(t, WhereRequest{Question: "helper in internal cli"}))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := renderWhere(&buf, raw, false); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.Contains(line, "internal/cli/same.go:") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d lines for one file, want 2:\n%s", n, buf.String())
	}
}

func TestWhereRebuildQuestionOnRealSymbols(t *testing.T) {
	ctx := context.Background()
	store := whereStore(t)
	root := filepath.Clean(filepath.Join("..", "..", ".."))
	p := golang.NewParser()
	var needsDoc string
	for _, rel := range []string{
		"pkg/kit/vectorstore/store.go",
		"internal/cli/vector_helper.go",
		"internal/vectorstore/cache.go",
		"internal/embedding/embedding.go",
		"internal/config/config.go",
	} {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		res, err := p.ParseFile(rel, b)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range res.Nodes {
			if n == nil || n.ID == "" {
				continue
			}
			if err := store.AddNode(ctx, n); err != nil {
				t.Fatal(err)
			}
			if n.Name == "NeedsReindex" {
				needsDoc = n.DocComment
			}
		}
	}
	if !strings.Contains(needsDoc, "rebuilt") {
		t.Fatalf("parsed NeedsReindex doc = %q", needsDoc)
	}
	// A symbol whose name is only the stems must not be pinned above the real one.
	mustAdd(t, store, &graph.Node{
		ID: "crowd", Type: graph.NodeFunction, Name: "EmbedChange",
		FilePath: "internal/embedding/crowd.go", Line: 1,
		DocComment: "embedding change helper",
	})
	v, _ := Lookup("where")
	q := "where is the vector index rebuilt when the embedding model changes"
	raw, err := v.Handle(WithView(ctx, []string{root}, ""), store, mustJSON(t, WhereRequest{Question: q}))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := renderWhere(&buf, raw, false); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	top := lines
	if len(top) > 5 {
		top = top[:5]
	}
	found := false
	for _, line := range top {
		if strings.Contains(line, "NeedsReindex") || strings.Contains(line, "syncVectorIndexContext") {
			found = true
		}
		if strings.Contains(line, "pkg/kit/vectorstore/store.go:") && strings.Contains(line, "NeedsReindex") && !strings.Contains(line, "rebuilt") {
			t.Errorf("NeedsReindex line dropped the real doc: %s", line)
		}
	}
	if !found {
		t.Fatalf("top 5:\n%s", strings.Join(top, "\n"))
	}
}

func TestWhereCommandAndTool(t *testing.T) {
	ctx := context.Background()
	store := whereStore(t)
	mustAdd(t, store, &graph.Node{
		ID: "exact", Type: graph.NodeFunction, Name: "DetectDefaultBranch",
		FilePath: "internal/gitutil/branch.go", Line: 40,
		DocComment: "DetectDefaultBranch reports the repository's default branch.",
	})
	dispatch := func(c context.Context, op string, payload json.RawMessage) (json.RawMessage, error) {
		v, ok := Lookup(op)
		if !ok {
			return nil, os.ErrNotExist
		}
		return v.Handle(ctx, store, payload)
	}
	var out bytes.Buffer
	found := false
	for _, c := range Commands(dispatch) {
		if c.Name() != "where" {
			continue
		}
		found = true
		c.SetOut(&out)
		c.SetArgs([]string{"where", "is", "DetectDefaultBranch"})
		if err := c.ExecuteContext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if !found {
		t.Fatal("where missing from Commands")
	}
	if !strings.Contains(out.String(), "internal/gitutil/branch.go:40 Function DetectDefaultBranch") {
		t.Fatalf("cli:\n%s", out.String())
	}
	for _, tool := range Tools(dispatch) {
		if tool.Name() != "where" {
			continue
		}
		text, ok := tool.Execute(ctx, map[string]any{"question": "DetectDefaultBranch", "json": true})
		if !ok || !strings.Contains(text, `"name":"DetectDefaultBranch"`) {
			t.Fatalf("mcp ok=%v\n%s", ok, text)
		}
		return
	}
	t.Fatal("where missing from Tools")
}

type fixedVectors struct{ hits []search.Hit }

func (f fixedVectors) Search(context.Context, string, int) ([]search.Hit, error) { return f.hits, nil }
func (fixedVectors) StaleInLastSearch() int                                      { return 0 }

type errVectors struct{}

func (errVectors) Search(context.Context, string, int) ([]search.Hit, error) {
	return nil, fmt.Errorf("embed down")
}
func (errVectors) StaleInLastSearch() int { return 0 }

func TestWhereFusesVectorListAndFallsBack(t *testing.T) {
	ctx := context.Background()
	store := whereStore(t)
	secret := &graph.Node{
		ID: "secret", Type: graph.NodeFunction, Name: "SecretHatch",
		FilePath: "internal/cli/secret.go", Line: 4,
		DocComment: "opens the secret hatch",
	}
	hidden := &graph.Node{
		ID: "hidden", Type: graph.NodeFunction, Name: "HiddenDoor",
		FilePath: "internal/cli/hidden.go", Line: 9,
		DocComment: "unrelated marker",
	}
	mustAdd(t, store, secret)
	mustAdd(t, store, hidden)
	v, _ := Lookup("where")
	ask := mustJSON(t, WhereRequest{Question: "where is the secret hatch"})
	raw, err := v.Handle(ctx, store, ask)
	if err != nil {
		t.Fatal(err)
	}
	text := renderText(t, raw)
	if strings.Contains(text, "HiddenDoor") {
		t.Fatalf("keyword search returned the vector-only symbol:\n%s", text)
	}
	if !strings.Contains(text, "SecretHatch") {
		t.Fatalf("keyword hit missing:\n%s", text)
	}
	kept := WithView(WithVectors(ctx, fixedVectors{hits: []search.Hit{{Node: hidden}}}), []string{"."}, "")
	if Vectors(kept) == nil {
		t.Fatal("WithView dropped the vector searcher")
	}
	raw, err = v.Handle(kept, store, ask)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(renderText(t, raw)), "\n")
	if len(lines) < 2 || !strings.Contains(lines[0], "SecretHatch") || !strings.Contains(lines[1], "HiddenDoor") {
		t.Fatalf("fusion order:\n%s", strings.Join(lines, "\n"))
	}
	raw, err = v.Handle(WithVectors(ctx, errVectors{}), store, ask)
	if err != nil {
		t.Fatal(err)
	}
	text = renderText(t, raw)
	if strings.Contains(text, "HiddenDoor") || !strings.Contains(text, "SecretHatch") {
		t.Fatalf("embed failure should keep the keyword list:\n%s", text)
	}
}

func TestWhereNearestDocSectionDoesNotOutrankCode(t *testing.T) {
	code := &graph.Node{
		ID: "needs", Type: graph.NodeFunction, Name: "NeedsReindex",
		FilePath: "pkg/kit/vectorstore/store.go", Line: 80,
		DocComment: "NeedsReindex reports that the vector index is rebuilt when the embedding model changes.",
	}
	doc := &graph.Node{
		ID: "section", Type: graph.NodeDocument, Name: "Incremental vectors",
		FilePath: "pkg/kit/vectorstore/README.md", Line: 12,
		DocComment: "The vector index is rebuilt when the embedding model changes.",
	}
	other := &graph.Node{
		ID: "relations", Type: graph.NodeDocument, Name: "Artifact relations",
		FilePath: "docs/artifact-relations.md", Line: 4,
		DocComment: "How relations are stored.",
	}
	// Keyword rank has the code symbol first, then enough other code that the
	// two documentation sections sit at the tail. They are the nearest
	// vector neighbours, which equal-weight fusion used to pull above the
	// code symbol.
	keyword := []search.Hit{{Node: code}}
	for i := 0; i < 8; i++ {
		keyword = append(keyword, search.Hit{Node: &graph.Node{
			ID: fmt.Sprintf("pad%d", i), Type: graph.NodeFunction, Name: fmt.Sprintf("Pad%d", i),
			FilePath: fmt.Sprintf("internal/pad/p%d.go", i), Line: 1,
		}})
	}
	keyword = append(keyword, search.Hit{Node: doc}, search.Hit{Node: other})
	vectors := []search.Hit{{Node: doc}, {Node: other}, {Node: code}}
	q := "where is the vector index rebuilt when the embedding model changes"
	got := fuseWhereRanks(keyword, vectors, q, 10)
	files := firstFiles(got, 10)
	if len(files) == 0 || files[0] != code.FilePath {
		t.Fatalf("top files = %v, want %s first", files, code.FilePath)
	}
	for i, f := range files {
		if i < 7 && (f == doc.FilePath || f == other.FilePath) {
			t.Fatalf("doc section entered the keyword head: %v", files)
		}
	}
}

func TestWhereDocCapLetsCodeIntoTheTop(t *testing.T) {
	var keyword []search.Hit
	for i := 0; i < 4; i++ {
		keyword = append(keyword, search.Hit{Node: &graph.Node{
			ID: fmt.Sprintf("doc%d", i), Type: graph.NodeDocument, Name: fmt.Sprintf("Notes %d", i),
			FilePath: fmt.Sprintf("docs/n%d.md", i), Line: 1,
		}})
	}
	var code []*graph.Node
	for i := 0; i < 8; i++ {
		n := &graph.Node{
			ID: fmt.Sprintf("fn%d", i), Type: graph.NodeFunction, Name: fmt.Sprintf("Fn%d", i),
			FilePath: fmt.Sprintf("internal/pkg/f%d.go", i), Line: i + 1,
		}
		code = append(code, n)
		keyword = append(keyword, search.Hit{Node: n})
	}
	// Documents are the nearest vectors. The code symbol the question is
	// about is only a later vector neighbour, and keyword rank has it after
	// four docs, outside a top 10 that docs would otherwise fill.
	vectors := []search.Hit{{Node: keyword[0].Node}, {Node: keyword[1].Node}, {Node: keyword[2].Node}, {Node: keyword[3].Node}, {Node: code[7]}}
	got := fuseWhereRanks(keyword, vectors, "where is the index rebuilt", 10)
	files := firstFiles(got, 10)
	docs := 0
	for _, f := range files {
		if strings.HasPrefix(f, "docs/") {
			docs++
		}
	}
	if docs != 2 {
		t.Fatalf("docs in top 10 = %d, want 2: %v", docs, files)
	}
	if !containsFile(files, "internal/pkg/f7.go") {
		t.Fatalf("code file missing from top 10: %v", files)
	}
}

func TestWhereVectorTailPullsALaterCodeFile(t *testing.T) {
	var keyword []search.Hit
	for i := 0; i < 12; i++ {
		keyword = append(keyword, search.Hit{Node: &graph.Node{
			ID: fmt.Sprintf("fn%d", i), Type: graph.NodeFunction, Name: fmt.Sprintf("Fn%d", i),
			FilePath: fmt.Sprintf("internal/pkg/f%d.go", i), Line: 1,
		}})
	}
	late := keyword[11].Node
	got := fuseWhereRanks(keyword, []search.Hit{{Node: late}}, "where does sync run", 10)
	files := firstFiles(got, 10)
	if !containsFile(files, "internal/pkg/f11.go") {
		t.Fatalf("vector neighbour outside the keyword top 10 did not enter it: %v", files)
	}
	if files[0] != "internal/pkg/f0.go" {
		t.Fatalf("keyword winner moved: %v", files)
	}
}

func TestWhereHandleKeepsCodeAheadOfNearestDoc(t *testing.T) {
	ctx := context.Background()
	store := whereStore(t)
	code := &graph.Node{
		ID: "needs", Type: graph.NodeFunction, Name: "NeedsReindex",
		FilePath: "pkg/kit/vectorstore/store.go", Line: 80,
		DocComment: "NeedsReindex reports that the vector index is rebuilt when the embedding model changes.",
	}
	doc := &graph.Node{
		ID: "section", Type: graph.NodeDocument, Name: "Incremental vectors",
		FilePath: "pkg/kit/vectorstore/README.md", Line: 12,
		DocComment: "The vector index is rebuilt when the embedding model changes.",
	}
	mustAdd(t, store, code)
	mustAdd(t, store, doc)
	for i := 0; i < 8; i++ {
		mustAdd(t, store, &graph.Node{
			ID: fmt.Sprintf("pad%d", i), Type: graph.NodeFunction, Name: fmt.Sprintf("Pad%d", i),
			FilePath: fmt.Sprintf("internal/pad/p%d.go", i), Line: 1,
			DocComment: "unrelated padding",
		})
	}
	v, _ := Lookup("where")
	q := "where is the vector index rebuilt when the embedding model changes"
	raw, err := v.Handle(WithVectors(ctx, fixedVectors{hits: []search.Hit{{Node: doc}, {Node: code}}}), store, mustJSON(t, WhereRequest{Question: q}))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(renderText(t, raw)), "\n")
	if len(lines) == 0 || !strings.Contains(lines[0], "NeedsReindex") {
		t.Fatalf("nearest doc section outranked the code symbol:\n%s", strings.Join(lines, "\n"))
	}
}

func TestWhereNamedDocCanLead(t *testing.T) {
	code := &graph.Node{ID: "fn", Type: graph.NodeFunction, Name: "WriteIndex", FilePath: "internal/index.go", Line: 3}
	var keyword []search.Hit
	keyword = append(keyword, search.Hit{Node: code})
	for i := 0; i < 6; i++ {
		keyword = append(keyword, search.Hit{Node: &graph.Node{
			ID: fmt.Sprintf("o%d", i), Type: graph.NodeFunction, Name: fmt.Sprintf("Other%d", i),
			FilePath: fmt.Sprintf("internal/o%d.go", i), Line: 1,
		}})
	}
	doc := &graph.Node{ID: "readme", Type: graph.NodeDocument, Name: "Vectors", FilePath: "pkg/kit/vectorstore/README.md", Line: 1}
	keyword = append(keyword, search.Hit{Node: doc})
	got := fuseWhereRanks(keyword, []search.Hit{{Node: doc}}, "where is the readme for vectors", 10)
	if len(got) == 0 || got[0].Node.ID != "readme" {
		t.Fatalf("top = %s, want the named readme first", namesOf(got))
	}
}

func TestWhereDocumentWordStaysCodeFirst(t *testing.T) {
	if queryNamesDoc("Where is a meeting transcript marked as an ordinary document during indexing?") {
		t.Fatal("queryNamesDoc treated domain word 'document' as a doc request")
	}
	if queryNamesDoc("How are documents synced?") {
		t.Fatal("queryNamesDoc treated domain word 'documents' as a doc request")
	}
	if !queryNamesDoc("where is the README for sync") {
		t.Fatal("queryNamesDoc missed 'README'")
	}
	code := &graph.Node{
		ID: "prop", Type: graph.NodeConstant, Name: "PropIsTranscript",
		FilePath: "pkg/kit/graph/schema.go", Line: 154,
		DocComment: "PropIsTranscript marks a document that is also a meeting transcript.",
	}
	doc := &graph.Node{
		ID: "doc", Type: graph.NodeDocument, Name: "Transcript docs",
		FilePath: "docs/transcripts.md", Line: 1,
		DocComment: "Transcripts are indexed as an ordinary document.",
	}
	keyword := []search.Hit{{Node: code}}
	for i := 0; i < 8; i++ {
		keyword = append(keyword, search.Hit{Node: &graph.Node{
			ID: fmt.Sprintf("p%d", i), Type: graph.NodeFunction, Name: fmt.Sprintf("Helper%d", i),
			FilePath: fmt.Sprintf("internal/p%d.go", i), Line: 1,
		}})
	}
	keyword = append(keyword, search.Hit{Node: doc})
	got := fuseWhereRanks(keyword, []search.Hit{{Node: doc}, {Node: code}}, "Where is a transcript marked as an ordinary document?", 10)
	files := firstFiles(got, 10)
	if len(files) == 0 || files[0] != code.FilePath {
		t.Fatalf("top files = %v, want %s first", files, code.FilePath)
	}
}

func TestWhereSparseKeywordFillsWithCodeVectors(t *testing.T) {
	keyword := []search.Hit{{Node: &graph.Node{
		ID: "k0", Type: graph.NodeFunction, Name: "OnlyHit", FilePath: "internal/only.go", Line: 1,
	}}}
	var vecs []search.Hit
	for i := 0; i < 8; i++ {
		typ := graph.NodeFunction
		switch i {
		case 0:
			typ = graph.NodeConstant
		case 1:
			typ = graph.NodeDBModel
		}
		vecs = append(vecs, search.Hit{Node: &graph.Node{
			ID: fmt.Sprintf("v%d", i), Type: typ, Name: fmt.Sprintf("Vec%d", i),
			FilePath: fmt.Sprintf("internal/v%d.go", i), Line: 1,
		}})
	}
	got := fuseWhereRanks(keyword, vecs, "where is billing handled", 10)
	files := firstFiles(got, 10)
	if len(files) != 9 {
		t.Fatalf("sparse keyword + 8 code vectors produced %d files (%v), want 9", len(files), files)
	}
	if files[0] != "internal/only.go" {
		t.Fatalf("keyword winner moved: %v", files)
	}
}

func TestWhereExactIdentifierOutranksNormalizedMatch(t *testing.T) {
	ctx := context.Background()
	store := whereStore(t)
	exact := &graph.Node{
		ID: "exact", Type: graph.NodeFunction, Name: "AutoSummarize",
		FilePath: "internal/other/exact.go", Line: 10,
	}
	normalized := &graph.Node{
		ID: "norm", Type: graph.NodeFunction, Name: "auto_summarize",
		FilePath: "internal/agents/auto_summarize.go", Line: 20,
		DocComment: "auto summarize agents configuration option",
	}
	mustAdd(t, store, normalized)
	mustAdd(t, store, exact)

	v, _ := Lookup("where")
	raw, err := v.Handle(ctx, store, mustJSON(t, WhereRequest{Question: "where is AutoSummarize agents configuration"}))
	if err != nil {
		t.Fatal(err)
	}
	var res WhereResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) < 2 || res.Hits[0].Name != "AutoSummarize" {
		t.Fatalf("hits = %+v, want exact AutoSummarize ranked first", res.Hits)
	}
}

func TestWhereOneHopCallerAndRouteProperties(t *testing.T) {
	ctx := context.Background()
	store := whereStore(t)
	guard := &graph.Node{
		ID: "ignored", Type: graph.NodeFunction, Name: "Ignored",
		FilePath: "internal/worker/attribute.go", Line: 73,
		DocComment: "Ignored reports whether a path is one CodeEagle writes itself so it must never trigger a runaway sync loop.",
	}
	caller := &graph.Node{
		ID: "onevent", Type: graph.NodeMethod, Name: "onEvent",
		FilePath: "internal/worker/supervisor.go", Line: 335,
	}
	mustAdd(t, store, guard)
	mustAdd(t, store, caller)
	if err := store.AddEdge(ctx, &graph.Edge{ID: "e1", Type: graph.EdgeCalls, SourceID: "onevent", TargetID: "ignored"}); err != nil {
		t.Fatal(err)
	}

	v, _ := Lookup("where")
	raw, err := v.Handle(ctx, store, mustJSON(t, WhereRequest{Question: "How does the worker avoid a runaway sync loop on filesystem events?"}))
	if err != nil {
		t.Fatal(err)
	}
	var res WhereResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	files := map[string]bool{}
	for _, h := range res.Hits {
		files[h.FilePath] = true
	}
	if !files["internal/worker/attribute.go"] || !files["internal/worker/supervisor.go"] {
		t.Fatalf("hits = %+v, want both attribute.go and supervisor.go", res.Hits)
	}
}

func TestWhereVectorTailSkipsTestsUnlessAsked(t *testing.T) {
	var keyword []search.Hit
	for i := 0; i < 8; i++ {
		keyword = append(keyword, search.Hit{Node: &graph.Node{
			ID: fmt.Sprintf("fn%d", i), Type: graph.NodeFunction, Name: fmt.Sprintf("Fn%d", i),
			FilePath: fmt.Sprintf("internal/pkg/f%d.go", i), Line: 1,
		}})
	}
	testVec := &graph.Node{
		ID: "e2e", Type: graph.NodeTestFile, Name: "views_test.go",
		FilePath: "internal/e2e/views_test.go", Line: 1,
	}
	testFnVec := &graph.Node{
		ID: "e2efn", Type: graph.NodeTestFunction, Name: "TestViews",
		FilePath: "internal/e2e/smoke_test.go", Line: 10,
	}
	codeVec := &graph.Node{
		ID: "real", Type: graph.NodeFunction, Name: "RealCode",
		FilePath: "internal/pkg/real.go", Line: 1,
	}
	vecs := []search.Hit{{Node: testVec}, {Node: testFnVec}, {Node: codeVec}}

	// Non-test query must skip vector test files in the tail.
	got := fuseWhereRanks(keyword, vecs, "where is the parser registry populated", 10)
	files := firstFiles(got, 10)
	if containsFile(files, "internal/e2e/views_test.go") || containsFile(files, "internal/e2e/smoke_test.go") {
		t.Fatalf("non-test query pulled test files from vectors: %v", files)
	}
	if !containsFile(files, "internal/pkg/real.go") {
		t.Fatalf("non-test query missed real code vector: %v", files)
	}

	// Test query allows test files from vectors in the tail.
	gotTests := fuseWhereRanks(keyword, vecs, "which tests cover the parser registry", 10)
	testFiles := firstFiles(gotTests, 10)
	if !containsFile(testFiles, "internal/e2e/views_test.go") {
		t.Fatalf("test query did not allow test file in vector tail: %v", testFiles)
	}
}

func TestWhereMixedCodeAndTestCapsTestsInTopLimit(t *testing.T) {
	// 8 test files ranked ahead of 6 code files in keyword+vector output.
	var keyword []search.Hit
	for i := 0; i < 8; i++ {
		keyword = append(keyword, search.Hit{Node: &graph.Node{
			ID: fmt.Sprintf("t%d", i), Type: graph.NodeTestFunction, Name: fmt.Sprintf("TestCase%d", i),
			FilePath: fmt.Sprintf("pkg/vectorstore/case%d_test.go", i), Line: 10,
		}})
	}
	for i := 0; i < 6; i++ {
		keyword = append(keyword, search.Hit{Node: &graph.Node{
			ID: fmt.Sprintf("c%d", i), Type: graph.NodeFunction, Name: fmt.Sprintf("Code%d", i),
			FilePath: fmt.Sprintf("pkg/vectorstore/code%d.go", i), Line: 20,
		}})
	}
	vecs := []search.Hit{{Node: &graph.Node{
		ID: "vt0", Type: graph.NodeTestFunction, Name: "TestExtra",
		FilePath: "pkg/vectorstore/extra_test.go", Line: 5,
	}}}

	mixedQ := "Where does the vector store defend against crashes, how does it rebuild, and which test covers it?"
	gotMixed := fuseWhereRanks(keyword, vecs, mixedQ, 10)
	mixedFiles := firstFiles(gotMixed, 10)
	mixedTests := 0
	for _, f := range mixedFiles {
		if strings.HasSuffix(f, "_test.go") {
			mixedTests++
		}
	}
	if mixedTests > 5 {
		t.Fatalf("mixed code+test query kept %d/10 test files (want <= 5): %v", mixedTests, mixedFiles)
	}
	for i := 0; i < 5; i++ {
		want := fmt.Sprintf("pkg/vectorstore/code%d.go", i)
		if !containsFile(mixedFiles, want) {
			t.Fatalf("mixed code+test query crowded out %s: %v", want, mixedFiles)
		}
	}

	// Pure test query must NOT cap tests.
	pureQ := "Which tests cover vector store rebuild and persistence?"
	gotPure := fuseWhereRanks(keyword, vecs, pureQ, 10)
	pureFiles := firstFiles(gotPure, 10)
	pureTests := 0
	for _, f := range pureFiles {
		if strings.HasSuffix(f, "_test.go") {
			pureTests++
		}
	}
	if pureTests < 8 {
		t.Fatalf("pure test query capped tests to %d/10: %v", pureTests, pureFiles)
	}
}

func namesOf(hits []search.Hit) string {
	var b strings.Builder
	for i, h := range hits {
		if i > 0 {
			b.WriteString(", ")
		}
		if h.Node != nil {
			b.WriteString(h.Node.Name)
		}
	}
	return b.String()
}

func firstFiles(hits []search.Hit, n int) []string {
	var out []string
	seen := map[string]bool{}
	for _, h := range hits {
		if h.Node == nil || h.Node.FilePath == "" || seen[h.Node.FilePath] {
			continue
		}
		seen[h.Node.FilePath] = true
		out = append(out, h.Node.FilePath)
		if len(out) >= n {
			break
		}
	}
	return out
}

func containsFile(files []string, want string) bool {
	for _, f := range files {
		if f == want {
			return true
		}
	}
	return false
}

func renderText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var buf bytes.Buffer
	if err := renderWhere(&buf, raw, false); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func whereStore(t *testing.T) graph.Store {
	t.Helper()
	s, err := embedded.NewStore(filepath.Join(t.TempDir(), "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mustAdd(t *testing.T, s graph.Store, n *graph.Node) {
	t.Helper()
	if err := s.AddNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
