package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/python"
	"github.com/imyousuf/CodeEagle/internal/parser/typescript"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
)

func searchSynthFixture(t *testing.T, opts synthrepo.Options, extraFiles map[string]string) (context.Context, graph.Store, *synthrepo.Repo) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	ctx := context.Background()
	repo, err := synthrepo.Generate(ctx, t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(extraFiles) > 0 {
		for rel, content := range extraFiles {
			full := filepath.Join(repo.Dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		runTestGit(t, repo.Dir, "add", "-A")
		runTestGit(t, repo.Dir, "commit", "-q", "-m", "add search fixture files")
	}

	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	reg := parser.NewRegistry()
	reg.Register(golang.NewParser())
	reg.Register(python.NewParser())
	reg.Register(typescript.NewParser())

	idx := indexer.NewIndexer(indexer.IndexerConfig{
		GraphStore:     s,
		LayerStore:     s,
		ParserRegistry: reg,
		RepoRoots:      []string{repo.Dir},
		Logger:         func(string, ...any) {},
	})
	if err := indexer.SyncFiles(ctx, idx, []string{repo.Dir}, t.TempDir(), false, "main"); err != nil {
		t.Fatal(err)
	}
	view, err := s.WithDirtyLayers(ctx, []string{repo.Dir})
	if err != nil {
		t.Fatal(err)
	}
	return WithView(ctx, []string{repo.Dir}, ""), view, repo
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false", "-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func executeSearch(t *testing.T, ctx context.Context, s graph.Store, r SearchRequest) (SearchResult, string) {
	t.Helper()
	v, ok := Lookup("search")
	if !ok {
		t.Fatal("missing search verb")
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := v.Handle(ctx, s, b)
	if err != nil {
		t.Fatal(err)
	}
	var res SearchResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := renderSearch(&out, raw, r); err != nil {
		t.Fatal(err)
	}
	return res, out.String()
}

type fileLine struct {
	file string
	line int
}

// runRawGitGrep runs plain `git grep -n -I --no-color` (what an agent runs)
// and also extracts the exact set of matched (file, line) pairs via -z.
func runRawGitGrep(t *testing.T, dir string, req SearchRequest) (rawOutput string, lineSet map[fileLine]bool, fileSet map[string]bool) {
	t.Helper()
	buildArgs := func(nul bool) []string {
		args := []string{"-C", dir, "grep", "-n", "-I", "--no-color"}
		if nul {
			args = append(args, "-z")
		}
		if req.Fixed {
			args = append(args, "-F")
		} else {
			args = append(args, "-E")
		}
		if req.IgnoreCase {
			args = append(args, "-i")
		}
		args = append(args, "-e", req.Pattern)
		if req.In != "" {
			args = append(args, "--", req.In)
		}
		return args
	}

	run := func(args []string) []byte {
		cmd := exec.Command("git", args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
				return nil
			}
			t.Fatalf("git %v: %v: %s", args, err, stderr.String())
		}
		return stdout.Bytes()
	}

	rawOutput = string(run(buildArgs(false)))
	hits := parseGitGrepOutput(run(buildArgs(true)), dir, "", "")
	lineSet = map[fileLine]bool{}
	fileSet = map[string]bool{}
	for _, h := range hits {
		lineSet[fileLine{file: h.relPath, line: h.line}] = true
		fileSet[h.relPath] = true
	}
	return rawOutput, lineSet, fileSet
}

func TestSearchRecallAndCompressionOnSynthrepo(t *testing.T) {
	extra := map[string]string{
		"packages/p000/auth.go": strings.Join([]string{
			"package p000",
			"",
			"// verifySession validates a request token and emits audit records.",
			"func verifySession(token string) error {",
			"\tif token == \"\" {",
			"\t\treturn auditToken(\"empty\", token)",
			"\t}",
			"\tif err := auditToken(\"check\", token); err != nil {",
			"\t\treturn err",
			"\t}",
			"\treturn auditToken(\"ok\", token)",
			"}",
			"",
			"func auditToken(stage, token string) error {",
			"\t_ = stage + token",
			"\treturn nil",
			"}",
			"",
		}, "\n"),
		"packages/p000/auth_test.go": strings.Join([]string{
			"package p000",
			"",
			"func TestVerifySessionEmpty() {",
			"\t_ = verifySession(\"\")",
			"\t_ = auditToken(\"test-empty\", \"\")",
			"}",
			"",
			"func TestVerifySessionValid() {",
			"\t_ = verifySession(\"valid-token-1\")",
			"\t_ = verifySession(\"valid-token-2\")",
			"\t_ = auditToken(\"test-valid\", \"valid-token-1\")",
			"}",
			"",
		}, "\n"),
		"packages/p001/test_entry.py": strings.Join([]string{
			"from .helper import helper",
			"",
			"def test_helper_values():",
			"    assert helper() == helper()",
			"    assert helper() > 0",
			"",
		}, "\n"),
		"packages/p002/entry.test.ts": strings.Join([]string{
			"import { helper } from './helper';",
			"",
			"export function testHelper(): boolean {",
			"  return helper() === helper();",
			"}",
			"",
		}, "\n"),
	}

	ctx, s, repo := searchSynthFixture(t, synthrepo.Options{Seed: 42, Files: 90, Packages: 6, History: 2}, extra)

	patterns := []struct {
		name string
		req  SearchRequest
	}{
		{"go_helper_call", SearchRequest{Pattern: "Helper"}},
		{"multi_lang_helper", SearchRequest{Pattern: "helper"}},
		{"return_keyword", SearchRequest{Pattern: "return"}},
		{"fmt_sprint", SearchRequest{Pattern: `fmt\.Sprint`}},
		{"go_package_decl", SearchRequest{Pattern: `^package p00`}},
		{"python_import", SearchRequest{Pattern: `from \.helper import`}},
		{"ts_export_func", SearchRequest{Pattern: `export function`}},
		{"regex_alternation", SearchRequest{Pattern: `Helper|helper`}},
		{"markdown_readme", SearchRequest{Pattern: `Entry calls`}},
		{"all_lang_funcs", SearchRequest{Pattern: `func F_|def f_|function f_`}},
		{"fixed_literal_parens", SearchRequest{Pattern: `helper()`, Fixed: true}},
		{"ignore_case_helper", SearchRequest{Pattern: `HELPER`, IgnoreCase: true}},
		{"scoped_go_pkg", SearchRequest{Pattern: `return`, In: "packages/p000"}},
		{"scoped_py_pkg", SearchRequest{Pattern: `helper`, In: "packages/p001"}},
		{"multi_hit_symbol", SearchRequest{Pattern: `auditToken`}},
		{"test_heavy_symbol", SearchRequest{Pattern: `verifySession`}},
		{"manifests_pattern", SearchRequest{Pattern: `example\.com/synth|pyproject|synth`}},
		{"history_comment", SearchRequest{Pattern: `history 1 seed 42`}},
		{"narrow_entry_func", SearchRequest{Pattern: `func F_entry\b`}},
		{"zero_match_pattern", SearchRequest{Pattern: `definitely_not_in_synthrepo_xyz123`}},
	}
	if len(patterns) != 20 {
		t.Fatalf("expected 20 patterns, got %d", len(patterns))
	}

	totalGrepChars := 0
	totalSearchChars := 0

	for _, tc := range patterns {
		t.Run(tc.name, func(t *testing.T) {
			grepOut, wantLines, wantFiles := runRawGitGrep(t, repo.Dir, tc.req)
			res, searchOut := executeSearch(t, ctx, s, tc.req)

			gotLines := map[fileLine]bool{}
			gotFiles := map[string]bool{}
			for _, f := range res.Files {
				gotFiles[f] = true
			}
			for _, g := range res.Groups {
				for _, m := range g.Matches {
					gotLines[fileLine{file: g.FilePath, line: m.Line}] = true
				}
			}

			// c1: Recall equals git grep (and precision equals git grep: exact match set).
			for fl := range wantLines {
				if !gotLines[fl] {
					t.Errorf("missed git grep match %s:%d", fl.file, fl.line)
				}
			}
			for fl := range gotLines {
				if !wantLines[fl] {
					t.Errorf("unexpected extra match %s:%d", fl.file, fl.line)
				}
			}
			for f := range wantFiles {
				if !gotFiles[f] {
					t.Errorf("missed git grep file %s", f)
				}
			}
			if res.TotalMatches != len(wantLines) {
				t.Errorf("TotalMatches = %d, want %d", res.TotalMatches, len(wantLines))
			}
			if res.TotalFiles != len(wantFiles) {
				t.Errorf("TotalFiles = %d, want %d", res.TotalFiles, len(wantFiles))
			}

			gc := utf8.RuneCountInString(grepOut)
			sc := utf8.RuneCountInString(searchOut)
			totalGrepChars += gc
			totalSearchChars += sc
			ratio := 0.0
			if gc > 0 {
				ratio = 100 * float64(sc) / float64(gc)
			}
			t.Logf("%-22s matches=%3d grep=%5d search=%4d (%.1f%%)", tc.name, len(wantLines), gc, sc, ratio)
		})
	}

	if totalGrepChars == 0 {
		t.Fatal("total grep chars is zero")
	}
	pct := 100 * float64(totalSearchChars) / float64(totalGrepChars)
	t.Logf("TOTAL across 20 patterns: grep=%d chars, search=%d chars (%.1f%%)", totalGrepChars, totalSearchChars, pct)

	// c2: output chars <= 25% of grep's on the same 20 patterns.
	if totalSearchChars*4 > totalGrepChars {
		t.Fatalf("output chars %d exceed 25%% of grep's %d chars (%.1f%%)", totalSearchChars, totalGrepChars, pct)
	}
}

func TestSearchGoldens(t *testing.T) {
	extra := map[string]string{
		"example.go": strings.Join([]string{
			"package sample",
			"",
			"// Target adds one.",
			"func Target(n int) int {",
			"\treturn helper(n) + 1",
			"}",
			"",
			"func helper(n int) int { return n }",
			"",
			"func Caller() int {",
			"\ta := Target(2)",
			"\tb := Target(3)",
			"\treturn a + b",
			"}",
			"",
		}, "\n"),
		"example_test.go": strings.Join([]string{
			"package sample",
			"",
			"func TestTarget() {",
			"\t_ = Target(1)",
			"\t_ = Target(2)",
			"}",
			"",
		}, "\n"),
	}
	ctx, s, _ := searchSynthFixture(t, synthrepo.Options{Seed: 7, Files: 24, Packages: 3, History: 1}, extra)

	cases := []struct {
		golden string
		req    SearchRequest
	}{
		{"symbol_grouped.golden", SearchRequest{Pattern: "Target"}},
		{"tests_expanded.golden", SearchRequest{Pattern: "Target", Tests: true}},
		{"directory_grouped.golden", SearchRequest{Pattern: "helper"}},
		{"budgeted.golden", SearchRequest{Pattern: "return", Budget: 180}},
	}

	update := os.Getenv("UPDATE_GOLDENS") == "1"
	for _, tc := range cases {
		t.Run(tc.golden, func(t *testing.T) {
			_, got := executeSearch(t, ctx, s, tc.req)
			goldenPath := filepath.Join("testdata", "search", tc.golden)
			if update {
				if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(goldenPath, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(goldenPath)
			if err != nil {
				t.Fatalf("golden unavailable: %v\nACTUAL:\n%s", err, got)
			}
			if got != string(want) {
				t.Fatalf("golden %s differs\nACTUAL:\n%s\nEXPECTED:\n%s", tc.golden, got, string(want))
			}
		})
	}
}

func TestSearchEnclosingSymbolNestingAndNoIndexFallback(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	src := strings.Join([]string{
		"import os",
		"",
		"class Service:",
		"    def handle(self):",
		"        return token_val",
		"    # class body token_val",
		"# top token_val",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "svc.py"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	m := memstore.New()
	ctx := WithView(context.Background(), []string{dir}, "")
	for _, n := range []*graph.Node{
		{ID: "cls", Type: graph.NodeClass, Name: "Service", QualifiedName: "Service", FilePath: "svc.py", Line: 3, EndLine: 6},
		{ID: "mtd", Type: graph.NodeMethod, Name: "handle", QualifiedName: "Service.handle", FilePath: "svc.py", Line: 4, EndLine: 5},
	} {
		if err := m.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}

	res, text := executeSearch(t, ctx, m, SearchRequest{Pattern: "token_val"})
	if res.TotalMatches != 3 || len(res.Groups) != 3 {
		t.Fatalf("expected 3 groups for nested/class/top matches, got %+v", res.Groups)
	}
	// Line 5 -> innermost Service.handle; line 6 -> Service; line 7 -> top-level ("").
	byLine := map[int]string{}
	for _, g := range res.Groups {
		for _, match := range g.Matches {
			byLine[match.Line] = g.Symbol
		}
	}
	if byLine[5] != "Service.handle" || byLine[6] != "Service" || byLine[7] != "" {
		t.Fatalf("enclosing symbols mismatch: %+v", byLine)
	}
	if strings.Contains(text, "cls") || strings.Contains(text, "mtd") {
		t.Fatalf("node IDs leaked into text:\n%s", text)
	}
	if !strings.Contains(text, "Service.handle:5") || !strings.Contains(text, "Service:6") || !strings.Contains(text, "top:7") {
		t.Fatalf("unexpected text:\n%s", text)
	}
}

func TestSearchBranchView(t *testing.T) {
	ctx, s, repo := searchSynthFixture(t, synthrepo.Options{Seed: 11, Files: 15, Packages: 3, History: 1}, nil)

	// Create a branch with a unique symbol and commit it without staying on it.
	runTestGit(t, repo.Dir, "checkout", "-q", "-b", "feature-search")
	branchFile := filepath.Join(repo.Dir, "packages", "p000", "branch_only.go")
	if err := os.WriteFile(branchFile, []byte("package p000\n\nfunc BranchUnique() string { return \"branch_sentinel_xyz\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repo.Dir, "add", "-A")
	runTestGit(t, repo.Dir, "commit", "-q", "-m", "branch only file")
	runTestGit(t, repo.Dir, "checkout", "-q", "main")

	// Main view must not see the branch-only sentinel.
	mainRes, _ := executeSearch(t, ctx, s, SearchRequest{Pattern: "branch_sentinel_xyz"})
	if mainRes.TotalMatches != 0 {
		t.Fatalf("main saw branch-only match: %+v", mainRes)
	}

	// Explicit branch view reads the branch tree directly via git grep <branch>.
	branchCtx := WithView(context.Background(), []string{repo.Dir}, "feature-search")
	branchStore := memstore.New()
	if err := branchStore.AddNode(branchCtx, &graph.Node{
		ID:       "branch-fn",
		Type:     graph.NodeFunction,
		Name:     "BranchUnique",
		FilePath: "packages/p000/branch_only.go",
		Line:     3,
		EndLine:  3,
	}); err != nil {
		t.Fatal(err)
	}
	branchRes, branchText := executeSearch(t, branchCtx, branchStore, SearchRequest{Pattern: "branch_sentinel_xyz"})
	if branchRes.TotalMatches != 1 || len(branchRes.Groups) != 1 || branchRes.Groups[0].Symbol != "BranchUnique" {
		t.Fatalf("branch search failed: %+v", branchRes)
	}
	if !strings.Contains(branchText, "packages/p000/branch_only.go:3 BranchUnique") {
		t.Fatalf("unexpected branch text:\n%s", branchText)
	}
}

func TestSearchCLIAndMCPAndValidation(t *testing.T) {
	ctx, s, _ := searchSynthFixture(t, synthrepo.Options{Seed: 3, Files: 15, Packages: 3, History: 1}, nil)
	dispatch := func(c context.Context, op string, payload json.RawMessage) (json.RawMessage, error) {
		v, ok := Lookup(op)
		if !ok {
			return nil, fmt.Errorf("missing verb %s", op)
		}
		return v.Handle(ctx, s, payload)
	}

	// CLI adapter
	var cmdOut bytes.Buffer
	foundCLI := false
	for _, c := range Commands(dispatch) {
		if c.Name() != "search" {
			continue
		}
		foundCLI = true
		c.SetArgs([]string{"Helper", "--json", "--in", "packages/p000"})
		c.SetOut(&cmdOut)
		if err := c.ExecuteContext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if !foundCLI {
		t.Fatal("search missing from Commands")
	}
	var parsed SearchResult
	if err := json.Unmarshal(cmdOut.Bytes(), &parsed); err != nil || parsed.TotalMatches == 0 {
		t.Fatalf("invalid CLI JSON: %v\n%s", err, cmdOut.String())
	}

	// MCP adapter
	foundMCP := false
	for _, tool := range Tools(dispatch) {
		if tool.Name() != "search" {
			continue
		}
		foundMCP = true
		text, ok := tool.Execute(ctx, map[string]any{"pattern": "Helper", "in": "packages/p000"})
		if !ok || !strings.Contains(text, "search Helper:") {
			t.Fatalf("MCP search failed: ok=%v\n%s", ok, text)
		}
	}
	if !foundMCP {
		t.Fatal("search missing from Tools")
	}

	// Stamp envelope
	stamped, err := Stamp("search", cmdOut.Bytes(), "main", 9, 1)
	if err != nil {
		t.Fatal(err)
	}
	var env SearchResult
	if err := json.Unmarshal(stamped, &env); err != nil {
		t.Fatal(err)
	}
	if env.View != "main" || env.Generation != 9 || env.PendingEmbeddings != 1 {
		t.Fatalf("unexpected stamped envelope: %+v", env)
	}

	// Validation errors
	v, _ := Lookup("search")
	for _, bad := range []struct {
		name    string
		ctx     context.Context
		payload string
	}{
		{"missing_pattern", ctx, `{}`},
		{"negative_budget", ctx, `{"pattern":"a","budget":-1}`},
		{"bad_limit", ctx, `{"pattern":"a","limit":-1}`},
		{"in_traversal", ctx, `{"pattern":"a","in":"../outside"}`},
		{"in_abs", ctx, `{"pattern":"a","in":"/etc/passwd"}`},
		{"invalid_regex", ctx, `{"pattern":"[unclosed"}`},
		{"missing_root", context.Background(), `{"pattern":"a"}`},
		{"bad_branch", WithView(context.Background(), []string{"/tmp"}, "-bad"), `{"pattern":"a"}`},
	} {
		t.Run(bad.name, func(t *testing.T) {
			if _, err := v.Handle(bad.ctx, s, json.RawMessage(bad.payload)); err == nil {
				t.Fatalf("expected error for %s", bad.name)
			}
		})
	}
}

func TestSearchBudgetEnforcement(t *testing.T) {
	ctx, s, _ := searchSynthFixture(t, synthrepo.Options{Seed: 5, Files: 60, Packages: 6, History: 1}, nil)
	for _, budget := range []int{200, 400, 800, 2000} {
		_, text := executeSearch(t, ctx, s, SearchRequest{Pattern: "return", Budget: budget})
		if n := utf8.RuneCountInString(text); n > budget {
			t.Fatalf("budget %d exceeded: got %d chars\n%s", budget, n, text)
		}
	}
}
