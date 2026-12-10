package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/imyousuf/CodeEagle/internal/answer"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/spf13/cobra"
)

const (
	searchMaxFilesPerDir    = 3
	searchMaxSymbolsPerFile = 5
	searchMaxLinesPerSymbol = 3
	searchMaxTestPreview    = 3
	searchMaxLimit          = 10000
	searchFileQueryCutoff   = 32
)

// SearchRequest carries parameters for the search verb. Fields shared with
// Request (Target, In, JSON, Fresh, Budget, Limit) intentionally keep identical
// JSON names and types so dispatchCodeVerb can inspect Fresh cleanly.
type SearchRequest struct {
	Pattern    string   `json:"pattern,omitempty"`
	Target     string   `json:"target,omitempty"`
	Patterns   []string `json:"patterns,omitempty"`
	In         string   `json:"in,omitempty"`
	Fixed      bool     `json:"fixed,omitempty"`
	IgnoreCase bool     `json:"ignore_case,omitempty"`
	Tests      bool     `json:"tests,omitempty"`
	JSON       bool     `json:"json,omitempty"`
	Fresh      bool     `json:"fresh,omitempty"`
	Budget     int      `json:"budget,omitempty"`
	Limit      int      `json:"limit,omitempty"`
}

// SearchMatch is a single git-grep matching line within a group.
type SearchMatch struct {
	Line int    `json:"line"`
	Text string `json:"text,omitempty"`
}

// SearchGroup aggregates all matches that fall within one enclosing symbol
// (or at file top-level when Symbol is empty) in a single file.
type SearchGroup struct {
	FilePath      string         `json:"file_path"`
	Symbol        string         `json:"symbol,omitempty"`
	QualifiedName string         `json:"qualified_name,omitempty"`
	SymbolType    graph.NodeType `json:"symbol_type,omitempty"`
	StartLine     int            `json:"start_line,omitempty"`
	EndLine       int            `json:"end_line,omitempty"`
	Test          bool           `json:"test,omitempty"`
	Matches       []SearchMatch  `json:"matches"`
}

// SearchResult is the structured JSON payload returned by the search verb.
// Its top-level view/generation/pending_embeddings fields are populated by Stamp.
type SearchResult struct {
	Roots             []string      `json:"roots,omitempty"`
	Method            string        `json:"method"`
	View              string        `json:"view"`
	Generation        uint64        `json:"generation"`
	PendingEmbeddings int           `json:"pending_embeddings"`
	Pattern           string        `json:"pattern"`
	Patterns          []string      `json:"patterns,omitempty"`
	In                string        `json:"in,omitempty"`
	TotalMatches      int           `json:"total_matches"`
	TotalSymbols      int           `json:"total_symbols"`
	TotalFiles        int           `json:"total_files"`
	TestMatches       int           `json:"test_matches"`
	TestFiles         int           `json:"test_files"`
	Files             []string      `json:"files"`
	Groups            []SearchGroup `json:"groups"`
	Truncated         bool          `json:"truncated,omitempty"`
	OmittedGroups     int           `json:"omitted_groups,omitempty"`
}

func init() {
	Register(Verb{
		Name:   "search",
		Op:     "search",
		CLI:    searchCommand,
		MCP:    searchTool{},
		Handle: handleSearch,
	})
}

func callSearch(ctx context.Context, r SearchRequest) (json.RawMessage, error) {
	d, ok := ctx.Value(dispatchKey{}).(Dispatch)
	if !ok {
		return nil, fmt.Errorf("code verb dispatcher unavailable")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return d(ctx, "search", b)
}

func searchCommand() *cobra.Command {
	var r SearchRequest
	cmd := &cobra.Command{
		Use:   "search <pattern>...",
		Short: "Structured grep mapped to enclosing symbols with collapsed tests and budgeted output",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r.Pattern = args[0]
			if len(args) > 1 {
				r.Patterns = append([]string(nil), args...)
			} else {
				r.Patterns = nil
			}
			data, err := callSearch(cmd.Context(), r)
			if err != nil {
				return err
			}
			return renderSearch(cmd.OutOrStdout(), data, r)
		},
	}
	cmd.Flags().BoolVarP(&r.Fixed, "fixed", "F", false, "interpret pattern as a fixed literal string")
	cmd.Flags().BoolVarP(&r.IgnoreCase, "ignore-case", "i", false, "ignore case distinctions")
	cmd.Flags().BoolVar(&r.Tests, "tests", false, "expand test matches instead of collapsing them")
	cmd.Flags().BoolVar(&r.JSON, "json", false, "print structured JSON")
	cmd.Flags().BoolVar(&r.Fresh, "fresh", false, "index latest changes before answering")
	cmd.Flags().IntVar(&r.Budget, "budget", answer.DefaultBudget, "maximum characters of text output")
	cmd.Flags().IntVar(&r.Limit, "limit", 0, "maximum symbol groups returned (0 = unlimited)")
	cmd.Flags().StringVar(&r.In, "in", "", "restrict search to a repository-relative file or directory")
	return cmd
}

type searchTool struct{}

func (searchTool) Name() string { return "search" }

func (searchTool) Description() string {
	return "Structured grep mapped to enclosing symbols with tests collapsed and budgeted output. Recall equals git grep by construction; json=true returns structured groups and matches."
}

func (searchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern":     map[string]any{"type": "string", "description": "Extended regex pattern (or literal when fixed=true)"},
			"patterns":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of patterns (ORed together)"},
			"in":          map[string]any{"type": "string", "description": "Restrict search to a repository-relative file or directory"},
			"fixed":       map[string]any{"type": "boolean", "description": "Treat pattern as a fixed literal string instead of regex"},
			"ignore_case": map[string]any{"type": "boolean", "description": "Case-insensitive matching"},
			"tests":       map[string]any{"type": "boolean", "description": "Expand test matches instead of collapsing them"},
			"json":        map[string]any{"type": "boolean", "description": "Return structured JSON"},
			"fresh":       map[string]any{"type": "boolean", "description": "Index latest changes before answering"},
			"budget":      map[string]any{"type": "integer", "minimum": 1, "description": "Maximum characters of text output"},
			"limit":       map[string]any{"type": "integer", "minimum": 0, "maximum": searchMaxLimit, "description": "Maximum symbol groups returned (0 = unlimited)"},
		},
		"anyOf": []any{
			map[string]any{"required": []string{"pattern"}},
			map[string]any{"required": []string{"patterns"}},
		},
	}
}

func (searchTool) Execute(ctx context.Context, args map[string]any) (string, bool) {
	b, err := json.Marshal(args)
	if err != nil {
		return err.Error(), false
	}
	var r SearchRequest
	if err := json.Unmarshal(b, &r); err != nil {
		return err.Error(), false
	}
	data, err := callSearch(ctx, r)
	if err != nil {
		return err.Error(), false
	}
	var out bytes.Buffer
	if err := renderSearch(&out, data, r); err != nil {
		return err.Error(), false
	}
	return out.String(), true
}

func decodeSearch(b json.RawMessage) (SearchRequest, error) {
	var r SearchRequest
	if err := json.Unmarshal(b, &r); err != nil {
		return r, err
	}
	seen := map[string]bool{}
	var patterns []string
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		patterns = append(patterns, p)
	}
	for _, p := range r.Patterns {
		add(p)
	}
	add(r.Pattern)
	if len(patterns) == 0 {
		add(r.Target)
	}
	if len(patterns) == 0 {
		return r, fmt.Errorf("pattern is required")
	}
	r.Pattern = patterns[0]
	r.Patterns = patterns
	if r.Limit < 0 || r.Limit > searchMaxLimit {
		return r, fmt.Errorf("limit must be 0..%d", searchMaxLimit)
	}
	if r.Budget < 0 {
		return r, fmt.Errorf("budget cannot be negative")
	}
	if r.In != "" {
		clean := filepath.ToSlash(filepath.Clean(r.In))
		if filepath.IsAbs(r.In) || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "-") {
			return r, fmt.Errorf("invalid --in path %q", r.In)
		}
		if clean == "." {
			r.In = ""
		} else {
			r.In = clean
		}
	}
	return r, nil
}

type rawGrepHit struct {
	root    string
	relPath string // path relative to root (forward slashes)
	display string // repo-relative path (prefixed with repo base if multi-root)
	line    int
	text    string
}

func handleSearch(ctx context.Context, s graph.Store, payload json.RawMessage) (json.RawMessage, error) {
	req, err := decodeSearch(payload)
	if err != nil {
		return nil, err
	}
	view, _ := ctx.Value(viewKey{}).(View)
	if len(view.Roots) == 0 {
		return nil, fmt.Errorf("repository root unavailable")
	}
	if view.Branch != "" && (strings.HasPrefix(view.Branch, "-") || strings.Contains(view.Branch, ":")) {
		return nil, fmt.Errorf("invalid branch %q", view.Branch)
	}

	multiRoot := len(view.Roots) > 1
	var hits []rawGrepHit
	for _, root := range view.Roots {
		rootHits, err := runGitGrep(ctx, root, view.Branch, req, multiRoot)
		if err != nil {
			return nil, err
		}
		hits = append(hits, rootHits...)
	}

	// Sort and deduplicate by (display, line) for deterministic recall.
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].display != hits[j].display {
			return hits[i].display < hits[j].display
		}
		return hits[i].line < hits[j].line
	})
	hits = dedupeHits(hits)

	// Load enclosing symbols only for files that actually matched git grep.
	symbolsByFile, err := loadSymbolsForHits(ctx, s, view.Roots, hits)
	if err != nil {
		return nil, err
	}

	result := buildSearchResult(view.Roots, req, hits, symbolsByFile)
	return json.Marshal(result)
}

func runGitGrep(ctx context.Context, root, branch string, req SearchRequest, multiRoot bool) ([]rawGrepHit, error) {
	inGitRepo := false
	if _, err := gitutil.MainWorktreeRoot(root); err == nil {
		inGitRepo = true
	}
	if branch != "" && !inGitRepo {
		return nil, fmt.Errorf("branch view %q requires a git repository", branch)
	}

	args := []string{"-C", root, "grep", "-n", "-I", "--no-color", "-z"}
	if !inGitRepo {
		args = append(args, "--no-index")
	}
	if req.Fixed {
		args = append(args, "-F")
	} else {
		args = append(args, "-E")
	}
	if req.IgnoreCase {
		args = append(args, "-i")
	}
	for _, pat := range req.Patterns {
		args = append(args, "-e", pat)
	}
	if branch != "" {
		args = append(args, branch)
	}
	pathspec := req.In
	prefix := ""
	if multiRoot {
		prefix = filepath.Base(root) + "/"
		if pathspec != "" {
			if pathspec == filepath.Base(root) {
				pathspec = ""
			} else if strings.HasPrefix(pathspec, prefix) {
				pathspec = strings.TrimPrefix(pathspec, prefix)
			} else {
				// Scoped to a different root in a multi-root workspace.
				return nil, nil
			}
		}
	}
	if pathspec != "" {
		args = append(args, "--", pathspec)
	} else if branch != "" {
		args = append(args, "--")
	}

	cmd := exec.CommandContext(ctx, "git", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("git grep: %s", msg)
		}
		return nil, fmt.Errorf("git grep: %w", err)
	}

	return parseGitGrepOutput(stdout.Bytes(), root, branch, prefix), nil
}

func parseGitGrepOutput(raw []byte, root, branch, prefix string) []rawGrepHit {
	if len(raw) == 0 {
		return nil
	}
	raw = bytes.TrimSuffix(raw, []byte{'\n'})
	lines := bytes.Split(raw, []byte{'\n'})
	hits := make([]rawGrepHit, 0, len(lines))
	branchColon := branch + ":"
	branchNull := branch + "\x00"
	for _, rec := range lines {
		if len(rec) == 0 {
			continue
		}
		s := string(rec)
		if branch != "" {
			if strings.HasPrefix(s, branchColon) {
				s = strings.TrimPrefix(s, branchColon)
			} else if strings.HasPrefix(s, branchNull) {
				s = strings.TrimPrefix(s, branchNull)
			}
		}
		parts := strings.SplitN(s, "\x00", 3)
		if len(parts) < 3 {
			continue
		}
		lineNo, err := strconv.Atoi(parts[1])
		if err != nil || lineNo <= 0 {
			continue
		}
		rel := filepath.ToSlash(filepath.Clean(parts[0]))
		rel = strings.TrimPrefix(rel, "./")
		text := strings.TrimSuffix(parts[2], "\r")
		hits = append(hits, rawGrepHit{
			root:    root,
			relPath: rel,
			display: prefix + rel,
			line:    lineNo,
			text:    text,
		})
	}
	return hits
}

func dedupeHits(hits []rawGrepHit) []rawGrepHit {
	if len(hits) <= 1 {
		return hits
	}
	out := hits[:0]
	for _, h := range hits {
		if len(out) > 0 && out[len(out)-1].display == h.display && out[len(out)-1].line == h.line {
			continue
		}
		out = append(out, h)
	}
	return out
}

func loadSymbolsForHits(ctx context.Context, s graph.Store, roots []string, hits []rawGrepHit) (map[string][]*graph.Node, error) {
	result := map[string][]*graph.Node{}
	if s == nil || len(hits) == 0 {
		return result, nil
	}

	type fileKey struct {
		root, relPath, display string
	}
	seenFiles := map[string]fileKey{}
	for _, h := range hits {
		if _, ok := seenFiles[h.display]; !ok {
			seenFiles[h.display] = fileKey{root: h.root, relPath: h.relPath, display: h.display}
		}
	}

	// Build candidate alternate paths for each root (linked worktree prefix, absolute path).
	mainBaseByRoot := map[string]string{}
	for _, root := range roots {
		if main, err := gitutil.MainWorktreeRoot(root); err == nil {
			mainBaseByRoot[root] = filepath.Base(main)
		}
	}

	if len(seenFiles) <= searchFileQueryCutoff {
		for display, fk := range seenFiles {
			candidates := candidateGraphPaths(fk.root, fk.relPath, display, mainBaseByRoot[fk.root])
			var syms []*graph.Node
			for _, p := range candidates {
				nodes, err := s.QueryNodes(ctx, graph.NodeFilter{FilePath: p})
				if err != nil {
					return nil, err
				}
				for _, n := range nodes {
					if symbol(n) {
						syms = append(syms, n)
					}
				}
				if len(nodes) > 0 {
					break
				}
			}
			if len(syms) > 0 {
				sortNodes(syms)
				result[display] = syms
			}
		}
		return result, nil
	}

	// Probe only matched files, even for large result sets.
	pathToDisplay := map[string]string{}
	for display, fk := range seenFiles {
		for _, p := range candidateGraphPaths(fk.root, fk.relPath, display, mainBaseByRoot[fk.root]) {
			pathToDisplay[p] = display
		}
	}
	var allNodes []*graph.Node
	seenNodes := map[string]bool{}
	for path := range pathToDisplay {
		nodes, err := s.QueryNodes(ctx, graph.NodeFilter{FilePath: path})
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			if !seenNodes[n.ID] {
				seenNodes[n.ID] = true
				allNodes = append(allNodes, n)
			}
		}
	}
	for _, n := range allNodes {
		if !symbol(n) || n.FilePath == "" {
			continue
		}
		display, ok := pathToDisplay[filepath.ToSlash(n.FilePath)]
		if !ok {
			display, ok = pathToDisplay[n.FilePath]
		}
		if ok {
			result[display] = append(result[display], n)
		}
	}
	for display := range result {
		sortNodes(result[display])
	}
	return result, nil
}

func candidateGraphPaths(root, relPath, display, mainBase string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	add(display)
	add(relPath)
	if mainBase != "" {
		add(mainBase + "/" + relPath)
	}
	if root != "" {
		add(filepath.ToSlash(filepath.Join(root, filepath.FromSlash(relPath))))
		add(filepath.Join(root, filepath.FromSlash(relPath)))
	}
	return out
}

func enclosingSymbol(syms []*graph.Node, line int) *graph.Node {
	var best *graph.Node
	bestSpan := 0
	for _, n := range syms {
		if n.Line <= 0 || n.Line > line {
			continue
		}
		end := n.EndLine
		if end < n.Line {
			end = n.Line
		}
		if line > end {
			continue
		}
		span := end - n.Line
		if best == nil || span < bestSpan || (span == bestSpan && symbolRank(n) > symbolRank(best)) {
			best = n
			bestSpan = span
		}
	}
	return best
}

func symbolRank(n *graph.Node) int {
	switch n.Type {
	case graph.NodeMethod, graph.NodeFunction, graph.NodeTestFunction:
		return 3
	case graph.NodeStruct, graph.NodeClass, graph.NodeInterface, graph.NodeEnum, graph.NodeType_:
		return 2
	default:
		return 1
	}
}

func displaySymbolName(n *graph.Node) string {
	if n == nil {
		return ""
	}
	if n.Type == graph.NodeMethod && n.QualifiedName != "" && !strings.Contains(n.QualifiedName, "/") {
		return n.QualifiedName
	}
	if n.Name != "" {
		return n.Name
	}
	return n.QualifiedName
}

func isTestMatch(filePath string, sym *graph.Node) bool {
	if sym != nil && isTest(sym) {
		return true
	}
	p := strings.ToLower(filepath.ToSlash(filePath))
	base := filepath.Base(p)
	switch {
	case strings.HasSuffix(base, "_test.go"),
		strings.HasSuffix(base, "_test.py"),
		strings.HasSuffix(base, "_test.rs"),
		strings.HasSuffix(base, "_test.rb"),
		strings.HasSuffix(base, "_test.exs"),
		strings.HasSuffix(base, "_spec.rb"):
		return true
	case strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py"):
		return true
	case strings.Contains(base, ".test."), strings.Contains(base, ".spec."):
		return true
	}
	for _, part := range strings.Split(p, "/") {
		switch part {
		case "test", "tests", "__tests__", "testing":
			return true
		}
	}
	return false
}

func buildSearchResult(roots []string, req SearchRequest, hits []rawGrepHit, symbolsByFile map[string][]*graph.Node) SearchResult {
	res := SearchResult{
		Roots:   roots,
		Method:  "search",
		Pattern: req.Pattern,
		In:      req.In,
		Files:   []string{},
		Groups:  []SearchGroup{},
	}
	if len(req.Patterns) > 1 {
		res.Patterns = req.Patterns
	}
	if len(hits) == 0 {
		return res
	}

	type groupKey struct {
		filePath string
		nodeID   string // "" for file top-level
	}
	groupIndex := map[groupKey]int{}
	fileSet := map[string]bool{}
	testFileSet := map[string]bool{}

	for _, h := range hits {
		sym := enclosingSymbol(symbolsByFile[h.display], h.line)
		isT := isTestMatch(h.display, sym)
		res.TotalMatches++
		fileSet[h.display] = true
		if isT {
			res.TestMatches++
			testFileSet[h.display] = true
		}

		nodeID := ""
		if sym != nil {
			nodeID = sym.ID
			if nodeID == "" {
				nodeID = fmt.Sprintf("%s:%d:%d:%s", sym.Type, sym.Line, sym.EndLine, sym.Name)
			}
		}
		key := groupKey{filePath: h.display, nodeID: nodeID}
		idx, exists := groupIndex[key]
		if !exists {
			g := SearchGroup{
				FilePath: h.display,
				Test:     isT,
			}
			if sym != nil {
				g.Symbol = displaySymbolName(sym)
				g.QualifiedName = sym.QualifiedName
				g.SymbolType = sym.Type
				g.StartLine = sym.Line
				g.EndLine = sym.EndLine
				if g.EndLine < g.StartLine {
					g.EndLine = g.StartLine
				}
			}
			idx = len(res.Groups)
			groupIndex[key] = idx
			res.Groups = append(res.Groups, g)
		}
		res.Groups[idx].Matches = append(res.Groups[idx].Matches, SearchMatch{
			Line: h.line,
			Text: h.text,
		})
	}

	// Deterministic ordering: production groups first, then test groups; within
	// each partition sort by file path, then first matching line, then symbol.
	sort.SliceStable(res.Groups, func(i, j int) bool {
		a, b := res.Groups[i], res.Groups[j]
		if a.Test != b.Test {
			return !a.Test
		}
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		if a.Matches[0].Line != b.Matches[0].Line {
			return a.Matches[0].Line < b.Matches[0].Line
		}
		return a.Symbol < b.Symbol
	})

	for _, g := range res.Groups {
		if g.Symbol != "" {
			res.TotalSymbols++
		}
	}
	for f := range fileSet {
		res.Files = append(res.Files, f)
	}
	sort.Strings(res.Files)
	res.TotalFiles = len(res.Files)
	res.TestFiles = len(testFileSet)

	if req.Limit > 0 && len(res.Groups) > req.Limit {
		res.OmittedGroups = len(res.Groups) - req.Limit
		res.Truncated = true
		res.Groups = res.Groups[:req.Limit]
	}
	return res
}

// renderSearch renders the search payload as JSON (when req.JSON is true) or
// compact, symbol-grouped, test-collapsed, budgeted text.
func renderSearch(w io.Writer, payload json.RawMessage, req SearchRequest) error {
	if req.JSON {
		var value any
		if err := json.Unmarshal(payload, &value); err != nil {
			return err
		}
		return json.NewEncoder(w).Encode(value)
	}
	var res SearchResult
	if err := json.Unmarshal(payload, &res); err != nil {
		return err
	}
	budget := req.Budget
	if budget <= 0 {
		budget = answer.DefaultBudget
	}
	_, err := io.WriteString(w, formatSearchText(res, req, budget))
	return err
}

type searchLine struct {
	text       string
	shortText  string
	isHeader   bool
	isDirHead  bool
	isTestHead bool
	inTests    bool
	dirID      int
	matches    int
	files      int
	isTestSum  bool
}

func formatSearchText(res SearchResult, req SearchRequest, budget int) string {
	header := formatSearchHeader(res)
	if res.TotalMatches == 0 {
		return header + "\n"
	}

	var prodGroups, testGroups []SearchGroup
	for _, g := range res.Groups {
		if g.Test {
			testGroups = append(testGroups, g)
		} else {
			prodGroups = append(prodGroups, g)
		}
	}

	lines := []searchLine{{text: header, isHeader: true}}
	nextDirID := 1
	lines = append(lines, buildPartitionLines(prodGroups, req.In != "", &nextDirID)...)

	if len(testGroups) > 0 {
		if req.Tests {
			lines = append(lines, searchLine{text: "tests:", isTestHead: true})
			testLines := buildPartitionLines(testGroups, req.In != "", &nextDirID)
			for i := range testLines {
				testLines[i].inTests = true
			}
			lines = append(lines, testLines...)
		} else {
			full, short := formatCollapsedTests(testGroups, res.TestMatches, res.TestFiles)
			lines = append(lines, searchLine{
				text:      full,
				shortText: short,
				isTestSum: true,
				matches:   res.TestMatches,
				files:     res.TestFiles,
			})
		}
	} else if res.TestMatches > 0 && !req.Tests {
		// Groups may have been truncated by --limit before reaching tests.
		full := fmt.Sprintf("tests: %s in %s  --tests to list",
			plural(res.TestMatches, "match", "matches"),
			plural(res.TestFiles, "file", "files"))
		lines = append(lines, searchLine{
			text:      full,
			isTestSum: true,
			matches:   res.TestMatches,
			files:     res.TestFiles,
		})
	}

	return fitSearchLines(lines, res, req, budget)
}

func formatSearchHeader(res SearchResult) string {
	pat := res.Pattern
	if len(res.Patterns) > 1 {
		pat = strings.Join(res.Patterns, "|")
	}
	if res.TotalMatches == 0 {
		return fmt.Sprintf("search %s: 0 matches", pat)
	}
	if res.TotalSymbols > 0 {
		return fmt.Sprintf("search %s: %s in %s, %s",
			pat,
			plural(res.TotalMatches, "match", "matches"),
			plural(res.TotalSymbols, "symbol", "symbols"),
			plural(res.TotalFiles, "file", "files"))
	}
	return fmt.Sprintf("search %s: %s in %s",
		pat,
		plural(res.TotalMatches, "match", "matches"),
		plural(res.TotalFiles, "file", "files"))
}

type fileBucket struct {
	path    string
	groups  []SearchGroup
	matches int
}

type dirBucket struct {
	dir     string
	files   []fileBucket
	matches int
}

func buildPartitionLines(groups []SearchGroup, scoped bool, nextDirID *int) []searchLine {
	if len(groups) == 0 {
		return nil
	}
	// Group by file preserving sorted order.
	var files []fileBucket
	for _, g := range groups {
		if len(files) == 0 || files[len(files)-1].path != g.FilePath {
			files = append(files, fileBucket{path: g.FilePath})
		}
		fb := &files[len(files)-1]
		fb.groups = append(fb.groups, g)
		fb.matches += len(g.Matches)
	}

	// Group files by directory preserving order.
	var dirs []dirBucket
	dirIndex := map[string]int{}
	for _, fb := range files {
		dir := filepath.ToSlash(filepath.Dir(fb.path))
		idx, ok := dirIndex[dir]
		if !ok {
			idx = len(dirs)
			dirIndex[dir] = idx
			dirs = append(dirs, dirBucket{dir: dir})
		}
		dirs[idx].files = append(dirs[idx].files, fb)
		dirs[idx].matches += fb.matches
	}

	var out []searchLine
	singleScopedDir := scoped && len(dirs) == 1
	for _, db := range dirs {
		if db.dir == "." || len(db.files) == 1 {
			for _, fb := range db.files {
				out = append(out, searchLine{
					text:    formatFileSummary(fb.path, fb.groups),
					matches: fb.matches,
					files:   1,
				})
			}
			continue
		}

		dirID := *nextDirID
		*nextDirID++
		dirHead := fmt.Sprintf("%s/ (%s):", db.dir, plural(len(db.files), "file", "files"))
		if db.matches != len(db.files) {
			dirHead = fmt.Sprintf("%s/ (%s, %s):", db.dir,
				plural(len(db.files), "file", "files"),
				plural(db.matches, "match", "matches"))
		}
		out = append(out, searchLine{text: dirHead, isDirHead: true, dirID: dirID})

		limit := searchMaxFilesPerDir
		if singleScopedDir {
			limit = len(db.files)
		}
		show := min(len(db.files), limit)
		for _, fb := range db.files[:show] {
			out = append(out, searchLine{
				text:    "  " + formatFileSummary(filepath.Base(fb.path), fb.groups),
				dirID:   dirID,
				matches: fb.matches,
				files:   1,
			})
		}
		if extra := db.files[show:]; len(extra) > 0 {
			extraMatches := 0
			for _, fb := range extra {
				extraMatches += fb.matches
			}
			out = append(out, searchLine{
				text:    fmt.Sprintf("  … +%s (%s)", plural(len(extra), "file", "files"), plural(extraMatches, "match", "matches")),
				dirID:   dirID,
				matches: extraMatches,
				files:   len(extra),
			})
		}
	}
	return out
}

func formatFileSummary(name string, groups []SearchGroup) string {
	if len(groups) == 1 {
		g := groups[0]
		lines := formatLineNumbers(g.Matches)
		if g.Symbol == "" {
			return fmt.Sprintf("%s:%s", name, lines)
		}
		return fmt.Sprintf("%s:%s %s", name, lines, g.Symbol)
	}
	show := min(len(groups), searchMaxSymbolsPerFile)
	parts := make([]string, 0, show+1)
	for _, g := range groups[:show] {
		sym := g.Symbol
		if sym == "" {
			sym = "top"
		}
		parts = append(parts, fmt.Sprintf("%s:%s", sym, formatLineNumbers(g.Matches)))
	}
	if extra := len(groups) - show; extra > 0 {
		parts = append(parts, fmt.Sprintf("+%d syms", extra))
	}
	return name + ": " + strings.Join(parts, ", ")
}

func formatLineNumbers(matches []SearchMatch) string {
	if len(matches) == 0 {
		return ""
	}
	show := min(len(matches), searchMaxLinesPerSymbol)
	nums := make([]string, 0, show+1)
	for _, m := range matches[:show] {
		nums = append(nums, strconv.Itoa(m.Line))
	}
	if extra := len(matches) - show; extra > 0 {
		nums = append(nums, fmt.Sprintf("+%d", extra))
	}
	return strings.Join(nums, ",")
}

func formatCollapsedTests(testGroups []SearchGroup, totalMatches, totalFiles int) (full, short string) {
	seen := map[string]bool{}
	var files []string
	for _, g := range testGroups {
		if !seen[g.FilePath] {
			seen[g.FilePath] = true
			files = append(files, g.FilePath)
		}
	}
	if totalFiles == 0 {
		totalFiles = len(files)
	}
	if totalMatches == 0 {
		for _, g := range testGroups {
			totalMatches += len(g.Matches)
		}
	}
	short = fmt.Sprintf("tests: %s in %s  --tests to list",
		plural(totalMatches, "match", "matches"),
		plural(totalFiles, "file", "files"))
	if len(files) == 0 {
		return short, short
	}
	preview := files
	if len(preview) > searchMaxTestPreview {
		preview = preview[:searchMaxTestPreview]
	}
	suffix := ""
	if rem := totalFiles - len(preview); rem > 0 {
		suffix = fmt.Sprintf(", +%d", rem)
	}
	full = fmt.Sprintf("tests: %s in %s (%s%s)  --tests to list",
		plural(totalMatches, "match", "matches"),
		plural(totalFiles, "file", "files"),
		strings.Join(preview, ", "),
		suffix)
	return full, short
}

func fitSearchLines(lines []searchLine, res SearchResult, req SearchRequest, budget int) string {
	shortened := make([]bool, len(lines))
	var droppable []int
	var testSums []int
	for i, l := range lines {
		switch {
		case l.isHeader || l.isDirHead || l.isTestHead:
		case l.isTestSum:
			testSums = append(testSums, i)
		default:
			droppable = append(droppable, i)
		}
	}

	render := func(keepContent int, dropTestSums bool) (string, int) {
		dropped := make([]bool, len(lines))
		for _, idx := range droppable[keepContent:] {
			dropped[idx] = true
		}
		if dropTestSums {
			for _, idx := range testSums {
				dropped[idx] = true
			}
		}

		// Drop directory headers whose children were all dropped, and drop the
		// "tests:" section header if no expanded test lines remain.
		activeDir := map[int]bool{}
		anyTestActive := false
		for i, l := range lines {
			if dropped[i] || l.isHeader || l.isDirHead || l.isTestHead {
				continue
			}
			if l.dirID > 0 {
				activeDir[l.dirID] = true
			}
			if l.inTests {
				anyTestActive = true
			}
		}

		var out []string
		omittedMatches := 0
		omittedFiles := 0
		for i, l := range lines {
			if dropped[i] {
				omittedMatches += l.matches
				omittedFiles += l.files
				continue
			}
			if l.isDirHead && !activeDir[l.dirID] {
				continue
			}
			if l.isTestHead && !anyTestActive {
				continue
			}
			text := l.text
			if shortened[i] && l.shortText != "" {
				text = l.shortText
			}
			out = append(out, text)
		}
		if omittedMatches > 0 || res.Truncated {
			out = append(out, formatOverflowFooter(omittedMatches, omittedFiles, res, req, budget))
		}
		s := strings.Join(out, "\n") + "\n"
		return s, utf8.RuneCountInString(s)
	}

	text, n := render(len(droppable), false)
	if n <= budget {
		return text
	}

	// Step 1: shorten collapsible summaries (e.g., collapsed tests preview).
	for i := len(lines) - 1; i >= 0; i-- {
		if !shortened[i] && lines[i].shortText != "" && lines[i].shortText != lines[i].text {
			shortened[i] = true
			if text, n = render(len(droppable), false); n <= budget {
				return text
			}
		}
	}

	// Step 2: binary-search the longest prefix of content lines that fits while
	// keeping the collapsed tests summary visible.
	lo, hi := 0, len(droppable)
	if _, n0 := render(0, false); n0 <= budget {
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if _, nm := render(mid, false); nm <= budget {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		text, _ = render(lo, false)
		return text
	}

	// Step 3: drop the test summary line too and binary-search remaining content.
	if _, n0 := render(0, true); n0 <= budget {
		lo, hi = 0, len(droppable)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if _, nm := render(mid, true); nm <= budget {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		text, _ = render(lo, true)
		return text
	}
	text, _ = render(0, true)
	return text
}

func formatOverflowFooter(omittedMatches, omittedFiles int, res SearchResult, req SearchRequest, budget int) string {
	nextBudget := max(budget*2, 8000)
	if res.Truncated && omittedMatches == 0 {
		nextLimit := max(req.Limit*2, 200)
		return fmt.Sprintf("… +%s omitted (--limit %d or --budget %d)",
			plural(res.OmittedGroups, "group", "groups"), nextLimit, nextBudget)
	}
	hint := fmt.Sprintf("--budget %d or --in <dir>", nextBudget)
	if res.Truncated {
		hint = fmt.Sprintf("--limit %d or --budget %d", max(req.Limit*2, 200), nextBudget)
	}
	if omittedFiles > 0 {
		return fmt.Sprintf("… +%s in %s (%s)",
			plural(omittedMatches, "more match", "more matches"),
			plural(omittedFiles, "file", "files"),
			hint)
	}
	return fmt.Sprintf("… +%s (%s)", plural(omittedMatches, "more match", "more matches"), hint)
}

func plural(n int, singular, pluralWord string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, pluralWord)
}
