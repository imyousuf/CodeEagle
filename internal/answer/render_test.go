package answer

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestQueryLineFormat(t *testing.T) {
	got := render(t, callersFixture(), Opts{})
	want := readGolden(t, "callers.txt")
	if got != want {
		t.Fatalf("callers text =\n%s\nwant =\n%s", got, want)
	}
	for _, id := range []string{"id-daemon", "id-sync-140", "id-test", "id-x"} {
		if strings.Contains(got, id) {
			t.Fatalf("text includes node id %s\n%s", id, got)
		}
	}
	if strings.Contains(got, "fourth") || strings.Contains(got, "fifth") {
		t.Fatalf("collapsed hits kept their source lines:\n%s", got)
	}
}

func TestCallSitesUsePositionsAndMergeDispatch(t *testing.T) {
	var hits []search.SymbolHit
	for _, target := range []string{"a", "b", "c"} {
		hits = append(hits, search.SymbolHit{ID: "caller", Name: "Run", FilePath: "run.go", Line: 10, Lines: []int{21, 24}, TargetID: target, Resolved: true, Confidence: "dispatch"})
	}
	a := Answer{Method: "callers", Queries: []Query{{Name: "M", Result: &search.SymbolResult{Results: hits}}}}
	got := render(t, a, Opts{Tests: TestsShow})
	for _, line := range []string{"run.go:21  Run -> 3 impls", "run.go:24  Run -> 3 impls"} {
		if strings.Count(got, line) != 1 {
			t.Fatalf("missing unique call site %q:\n%s", line, got)
		}
	}
	if strings.Contains(got, "run.go:10") || !strings.Contains(got, "2 sites") {
		t.Fatalf("declaration position or duplicate site count:\n%s", got)
	}
}

func TestFindSymbolAndMultiNameGoldens(t *testing.T) {
	find := Answer{Method: "find_symbol", Queries: []Query{{
		Name: "Run",
		Result: &search.SymbolResult{Results: []search.SymbolHit{
			{ID: "id-run", Name: "Run", Type: graph.NodeFunction, FilePath: "run.go", Line: 7, Text: "func Run()"},
			{ID: "id-test", Name: "TestRun", Type: graph.NodeTestFunction, FilePath: "run_test.go", Line: 3, Text: "func TestRun(t *testing.T)"},
		}},
	}}}
	if got := render(t, find, Opts{}); got != readGolden(t, "find_symbol.txt") {
		t.Fatalf("find_symbol text =\n%s\nwant =\n%s", got, readGolden(t, "find_symbol.txt"))
	}
	multi := Answer{Method: "callers", Queries: []Query{
		{Name: "A", Result: &search.SymbolResult{Results: []search.SymbolHit{
			{Name: "fa", Type: graph.NodeFunction, FilePath: "a.go", Line: 1, Text: "bodya", Resolved: true},
		}}},
		{Name: "B", Defs: []search.SymbolHit{
			{Name: "B", Type: graph.NodeFunction, FilePath: "b.go", Line: 2},
		}, Result: &search.SymbolResult{Results: []search.SymbolHit{
			{Name: "fb", Type: graph.NodeFunction, FilePath: "b.go", Line: 4, Text: "bodyb", Resolved: true},
		}}},
	}}
	if got := render(t, multi, Opts{}); got != readGolden(t, "multi.txt") {
		t.Fatalf("multi text =\n%s\nwant =\n%s", got, readGolden(t, "multi.txt"))
	}
}

func TestJSONMatchesHistoricalObject(t *testing.T) {
	result := jsonFixture()
	a := Answer{Method: "callers", Queries: []Query{{Name: "Run", Result: result}}}
	var got bytes.Buffer
	if err := Render(&got, a, Opts{Format: FormatJSON, IDs: true, Tests: TestsShow, Budget: 10}); err != nil {
		t.Fatal(err)
	}
	want := readGolden(t, "symbol.json")
	if got.String() != want {
		t.Fatalf("json =\n%s\nwant =\n%s", got.String(), want)
	}
	var enc bytes.Buffer
	if err := json.NewEncoder(&enc).Encode(result); err != nil {
		t.Fatal(err)
	}
	if got.String() != enc.String() {
		t.Fatalf("json drifted from encoding/json:\n%s\n%s", got.String(), enc.String())
	}
	// A second name merges into one object of the same shape, sorted like search.
	second := &search.SymbolResult{View: "worktree", Generation: 4, PendingEmbeddings: 0, Results: []search.SymbolHit{
		{ID: "early", Name: "Early", Type: graph.NodeFunction, FilePath: "a.go", Line: 1, Resolved: true},
	}}
	merged := Answer{Method: "callers", Queries: []Query{{Name: "Run", Result: result}, {Name: "Early", Result: second}}}
	got.Reset()
	if err := Render(&got, merged, Opts{Format: FormatJSON}); err != nil {
		t.Fatal(err)
	}
	var decoded search.SymbolResult
	if err := json.Unmarshal(got.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.View != "worktree" || decoded.Generation != 4 || decoded.PendingEmbeddings != 1 || len(decoded.Results) != 2 {
		t.Fatalf("merged = %+v", decoded)
	}
	if decoded.Results[0].FilePath != "a.go" || decoded.Results[1].FilePath != "run.go" {
		t.Fatalf("merged order = %+v", decoded.Results)
	}
	if !strings.Contains(got.String(), `"id":"id"`) || !strings.Contains(got.String(), `"text":"Run()"`) {
		t.Fatalf("merged json dropped fields: %s", got.String())
	}
}

func TestRulesPathsLineCollapseTestsOrderBudget(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc Run() { keep this line }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "secret.go"), []byte("SECRET-LINE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	long := "  " + strings.Repeat("x", 120) + "\n"
	a := Answer{Method: "refs", Queries: []Query{{
		Name: "Run",
		Defs: []search.SymbolHit{
			{Name: "Run", Type: graph.NodeFunction, FilePath: filepath.Join(root, "main.go"), Line: 1, ID: "def-id"},
		},
		Result: &search.SymbolResult{Results: []search.SymbolHit{
			{ID: "node-SHOULD-NOT-SHOW", Name: "Late", Type: graph.NodeFunction, FilePath: "pkg/b/y.go", Line: 2, Text: long, Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "Mid", Type: graph.NodeFunction, FilePath: "internal/zzz/a.go", Line: 9, Text: "from file", Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "EarlyFile", Type: graph.NodeFunction, FilePath: "internal/zzz/b.go", Line: 1, Text: "b", Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "Cmd", Type: graph.NodeFunction, FilePath: "cmd/a/x.go", Line: 3, Text: "c", Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "Read", Type: graph.NodeFunction, FilePath: filepath.Join(root, "main.go"), Line: 2, Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "Secret", Type: graph.NodeFunction, FilePath: filepath.Join(other, "secret.go"), Line: 1, Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "T1", Type: graph.NodeFunction, FilePath: "pkg/b/y_test.go", Line: 1, Text: "t1", Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "T2", Type: graph.NodeFunction, FilePath: "pkg/b/y_test.go", Line: 2, Text: "t2", Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "T3", Type: graph.NodeFunction, FilePath: "pkg/b/y_test.go", Line: 3, Text: "t3", Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "T4", Type: graph.NodeFunction, FilePath: "pkg/b/y_test.go", Line: 4, Text: "t4", Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "Same", Type: graph.NodeFunction, FilePath: "cmd/a/x.go", Line: 10, Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "Same", Type: graph.NodeFunction, FilePath: "cmd/a/x.go", Line: 11, Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "Same", Type: graph.NodeFunction, FilePath: "cmd/a/x.go", Line: 12, Resolved: true},
			{ID: "node-SHOULD-NOT-SHOW", Name: "Same", Type: graph.NodeFunction, FilePath: "cmd/a/x.go", Line: 13, Text: "dropped-source", Resolved: true},
			{Name: "OnlyLine", Type: graph.NodeFunction, FilePath: "cmd/a/x.go", Lines: []int{8}, Text: "from-lines", Resolved: true},
		}},
	}}}
	got := render(t, a, Opts{Root: root, Roots: []string{root}})
	if strings.Contains(got, "node-SHOULD-NOT-SHOW") || strings.Contains(got, "def-id") || strings.Contains(got, "SECRET-LINE") {
		t.Fatalf("ids or an outside file leaked:\n%s", got)
	}
	if strings.Contains(got, root) {
		t.Fatalf("absolute root %s leaked:\n%s", root, got)
	}
	rel := strings.Index(got, "main.go:2  Read  func Run() { keep this line }")
	if rel < 0 {
		t.Fatalf("working-tree line was not read:\n%s", got)
	}
	if !strings.Contains(got, "(func main.go:1)") {
		t.Fatalf("definition was not made repo-relative:\n%s", got)
	}
	if strings.Contains(got, strings.Repeat("x", 101)) || !strings.Contains(got, strings.Repeat("x", 100)) {
		t.Fatalf("source line was not trimmed to 100 characters:\n%s", got)
	}
	if !strings.Contains(got, "  … +3 in cmd/a (cmd/a/x.go:11 cmd/a/x.go:12 cmd/a/x.go:13)") {
		t.Fatalf("hits past the third in cmd/a/x.go were not collapsed:\n%s", got)
	}
	if strings.Contains(got, "dropped-source") {
		t.Fatalf("collapsed source was printed:\n%s", got)
	}
	if !strings.Contains(got, "tests: 4 sites in 1 file (pkg/b/y_test.go:1 T1, pkg/b/y_test.go:2 T2, pkg/b/y_test.go:3 T3, pkg/b/y_test.go:4 T4)  --tests to list") {
		t.Fatalf("tests were not collapsed:\n%s", got)
	}
	order := []string{"cmd/a/x.go:3", "cmd/a/x.go:8", "cmd/a/x.go:10", "internal/zzz/a.go:9", "internal/zzz/b.go:1", "main.go:2", "pkg/b/y.go:2"}
	at := 0
	for _, loc := range order {
		i := strings.Index(got, loc)
		if i < at {
			t.Fatalf("%s out of order (service, path, line)\n%s", loc, got)
		}
		at = i
	}
	if testsAt, prodAt := strings.Index(got, "tests:"), strings.Index(got, "pkg/b/y.go:2"); testsAt < prodAt {
		t.Fatalf("tests sorted before a non-test hit:\n%s", got)
	}
	shown := render(t, a, Opts{Root: root, Tests: TestsShow})
	if strings.Contains(shown, "--tests to list") || !strings.Contains(shown, "pkg/b/y_test.go:1  T1  t1") || !strings.Contains(shown, "… +1 in pkg/b (pkg/b/y_test.go:4)") {
		t.Fatalf("--tests did not list test sites:\n%s", shown)
	}
	withIDs := render(t, a, Opts{Root: root, IDs: true})
	if !strings.Contains(withIDs, "node-SHOULD-NOT-SHOW") {
		t.Fatalf("--ids hid node ids:\n%s", withIDs)
	}
}

func TestBudgetKeepsLocations(t *testing.T) {
	var hits []search.SymbolHit
	for i := 0; i < 14; i++ {
		hits = append(hits, search.SymbolHit{
			ID: "id-budget", Name: "FunctionName", Type: graph.NodeFunction, Resolved: true,
			FilePath: filepath.Join("internal", "service", "component", "file"+two(i)+".go"),
			Line:     10, Text: strings.Repeat("y", 100),
		})
	}
	a := Answer{Method: "callers", Queries: []Query{{Name: "Target", Result: &search.SymbolResult{Results: hits}}}}
	got := render(t, a, Opts{})
	if n := utf8.RuneCountInString(got); n > DefaultBudget {
		t.Fatalf("default budget %d, got %d characters\n%s", DefaultBudget, n, got)
	}
	for i := 0; i < 14; i++ {
		loc := "internal/service/component/file" + two(i) + ".go:10"
		if !strings.Contains(got, loc) {
			t.Fatalf("missing %s under the default budget\n%s", loc, got)
		}
	}
	if strings.Contains(got, "+") && strings.Contains(got, "more:") {
		t.Fatalf("locations fit, but the answer still reported a cut:\n%s", got)
	}

	tight := render(t, a, Opts{Budget: 400, Limit: 20})
	if n := utf8.RuneCountInString(tight); n > 400 {
		t.Fatalf("budget 400, got %d\n%s", n, tight)
	}
	if !strings.Contains(tight, "+") || !strings.Contains(tight, "--limit 50 or --budget 8000") {
		t.Fatalf("tight budget did not offer expansion:\n%s", tight)
	}
	// The search itself stopped early. Say so even when every fetched site fits.
	marked := render(t, Answer{Method: "callers", Queries: []Query{{Name: "Target", Result: &search.SymbolResult{
		Truncated: true,
		Results:   []search.SymbolHit{{Name: "Only", Type: graph.NodeFunction, FilePath: "a.go", Line: 1, Resolved: true}},
	}}}}, Opts{Limit: 20})
	if !strings.Contains(marked, "+more: --limit 50 or --budget 8000") || !strings.Contains(marked, "a.go:1") {
		t.Fatalf("truncated search was not reported:\n%s", marked)
	}
}

func TestAbsoluteTestingParentIsNotATest(t *testing.T) {
	root := filepath.Join(t.TempDir(), "testing", "repo")
	prod := filepath.Join(root, "pkg", "foo.go")
	testFile := filepath.Join(root, "tests", "bar.go")
	if err := os.MkdirAll(filepath.Dir(prod), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(testFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prod, []byte("package pkg\nfunc Foo() { return }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(testFile, []byte("package tests\nfunc TestBar() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := Answer{Method: "refs", Queries: []Query{{
		Name: "Foo",
		Result: &search.SymbolResult{Results: []search.SymbolHit{
			{ID: "abs-prod", Name: "Use", Type: graph.NodeFunction, FilePath: prod, Line: 2, Resolved: true},
			{ID: "abs-test", Name: "TestBar", Type: graph.NodeFunction, FilePath: testFile, Line: 2, Resolved: true},
		}},
	}}}
	got := render(t, a, Opts{Root: root})
	if strings.Contains(got, "abs-prod") || strings.Contains(got, root) || strings.Contains(got, "testing/repo") {
		t.Fatalf("absolute path or id leaked:\n%s", got)
	}
	if !strings.Contains(got, "pkg/foo.go:2  Use  func Foo() { return }") {
		t.Fatalf("production source line missing:\n%s", got)
	}
	if strings.Contains(got, "tests: 2 sites") || strings.HasPrefix(strings.TrimSpace(got), "tests:") {
		t.Fatalf("production hit under a testing parent was classified as a test:\n%s", got)
	}
	if !strings.Contains(got, "tests: 1 site in 1 file (tests/bar.go:2 TestBar)") {
		t.Fatalf("in-repo tests directory was not collapsed:\n%s", got)
	}
}

func TestTightTestBudgetKeepsFiles(t *testing.T) {
	var hits []search.SymbolHit
	for i := 0; i < 8; i++ {
		hits = append(hits, search.SymbolHit{
			Name: "TestVeryLongFunctionName", Type: graph.NodeTestFunction, Resolved: true,
			FilePath: "internal/pkg/file_" + two(i) + "_test.go", Line: 10 + i,
			Text: strings.Repeat("t", 80),
		})
	}
	got := render(t, Answer{Method: "callers", Queries: []Query{{
		Name: "Target", Result: &search.SymbolResult{Results: hits},
	}}}, Opts{Budget: 450})
	if n := utf8.RuneCountInString(got); n > 450 {
		t.Fatalf("budget 450, got %d\n%s", n, got)
	}
	for i := 0; i < 8; i++ {
		file := "internal/pkg/file_" + two(i) + "_test.go"
		if !strings.Contains(got, file) {
			t.Fatalf("budget cut hid %s\n%s", file, got)
		}
	}
}

func TestRecordedCallersProbeStaysSmall(t *testing.T) {
	// Hits from the ce-smoke callers probe at the pinned checkout. Text must
	// name every file the JSON result named and stay under the p50 cap.
	hits := []search.SymbolHit{
		{Name: "TestDetectDefaultBranch_NoRepos", Type: graph.NodeTestFunction, FilePath: "internal/gitutil/branch_test.go", Line: 26, Resolved: true},
		{Name: "TestDetectDefaultBranch_InvalidPath", Type: graph.NodeTestFunction, FilePath: "internal/gitutil/branch_test.go", Line: 33, Resolved: true},
		{Name: "TestDefaultBranchSmokeShapes", Type: graph.NodeTestFunction, FilePath: "internal/gitutil/default_smoke_test.go", Line: 22, Resolved: true},
	}
	got := render(t, Answer{Method: "callers", Queries: []Query{{
		Name: "DetectDefaultBranch", Result: &search.SymbolResult{Results: hits},
	}}}, Opts{})
	if n := utf8.RuneCountInString(got); n > 1500 {
		t.Fatalf("probe text is %d characters\n%s", n, got)
	}
	for _, file := range []string{"internal/gitutil/branch_test.go", "internal/gitutil/default_smoke_test.go"} {
		if !strings.Contains(got, file) {
			t.Fatalf("missing %s\n%s", file, got)
		}
	}
}

func TestSplitNames(t *testing.T) {
	got := SplitNames([]string{"A, B", "C", "  ", "D,E"})
	want := []string{"A", "B", "C", "D", "E"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("SplitNames = %q", got)
	}
	if SplitNames(nil) != nil && len(SplitNames(nil)) != 0 {
		t.Fatalf("empty = %#v", SplitNames(nil))
	}
}

func callersFixture() Answer {
	hit := func(id, name, path string, line int, text string, resolved bool, kind graph.NodeType) search.SymbolHit {
		return search.SymbolHit{ID: id, Name: name, Type: kind, FilePath: path, Line: line, Text: text, Resolved: resolved}
	}
	return Answer{Method: "callers", Queries: []Query{{
		Name: "DetectDefaultBranch",
		Defs: []search.SymbolHit{
			hit("id-def", "DetectDefaultBranch", "internal/gitutil/branch.go", 40, "func DetectDefaultBranch(root string)", false, graph.NodeFunction),
		},
		Result: &search.SymbolResult{Results: []search.SymbolHit{
			hit("id-daemon", "(*owner).open", "internal/cli/daemon_owner.go", 212, "branch, err := gitutil.DetectDefaultBranch(root)", true, graph.NodeMethod),
			hit("id-sync-88", "RunSync", "internal/indexer/sync.go", 88, "def, err := gitutil.DetectDefaultBranch(repo)", true, graph.NodeFunction),
			hit("id-sync-100", "RunSync", "internal/indexer/sync.go", 100, "second", true, graph.NodeFunction),
			hit("id-sync-110", "RunSync", "internal/indexer/sync.go", 110, "third", true, graph.NodeFunction),
			hit("id-sync-140", "RunSync", "internal/indexer/sync.go", 140, "fourth", true, graph.NodeFunction),
			hit("id-sync-150", "RunSync", "internal/indexer/sync.go", 150, "fifth", true, graph.NodeFunction),
			hit("id-indexer", "Index", "internal/indexer/indexer.go", 77, "idx", true, graph.NodeFunction),
			hit("id-layers", "build", "internal/indexer/layers.go", 61, "lay", true, graph.NodeFunction),
			hit("id-x", "f", "internal/x.go", 10, "d.DetectDefaultBranch()", false, graph.NodeFunction),
			hit("id-test", "TestViews", "internal/e2e/views_test.go", 88, "call", true, graph.NodeFunction),
			hit("id-test-2", "TestViewsAgain", "internal/e2e/views_test.go", 120, "call2", true, graph.NodeFunction),
			hit("id-branch-test", "TestBranch", "internal/gitutil/branch_test.go", 10, "tb", true, graph.NodeFunction),
			hit("id-find-test", "TestSymbol", "internal/cli/find_symbol_test.go", 40, "ts", true, graph.NodeFunction),
		}},
	}}}
}

func jsonFixture() *search.SymbolResult {
	return &search.SymbolResult{
		View: "worktree", Generation: 3, PendingEmbeddings: 1,
		Results: []search.SymbolHit{{
			ID: "id", Name: "Run", QualifiedName: "pkg.Run", Type: graph.NodeFunction,
			FilePath: "run.go", Line: 7, TargetID: "tgt", Kind: "CALLS", Resolved: true,
			Text: "Run()", Lines: []int{7}, Via: "lexical", Confidence: "static",
		}},
	}
}

func render(t *testing.T, a Answer, o Opts) string {
	t.Helper()
	var buf bytes.Buffer
	if err := Render(&buf, a, o); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func readGolden(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		t.Fatalf("%s has no trailing newline", name)
	}
	return string(b)
}

func two(n int) string {
	if n < 10 {
		return "0" + string(rune('0'+n))
	}
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}
