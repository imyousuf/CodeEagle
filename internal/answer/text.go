package answer

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// piece is one output line. full is the preferred text. short drops the
// source excerpt but keeps every location the line stands for. rank 1
// shortens before rank 2. A piece that is not droppable is the header.
type piece struct {
	full, short string
	sites       int
	rank        int
	droppable   bool
}

func renderText(a Answer, o Opts) string {
	if o.Budget <= 0 {
		o.Budget = DefaultBudget
	}
	cache := &lineCache{roots: o.roots()}
	var pieces []piece
	truncated := false
	for _, q := range a.Queries {
		if q.Result != nil && q.Result.Truncated {
			truncated = true
		}
		pieces = append(pieces, queryPieces(a.Method, q, o, cache)...)
	}
	if len(pieces) == 0 {
		pieces = append(pieces, piece{full: headerLine(a.Method, "", nil, nil)})
	}
	return fit(pieces, o.Budget, o.Limit, truncated)
}

func (o Opts) roots() []string {
	var out []string
	if o.Root != "" {
		out = append(out, o.Root)
	}
	out = append(out, o.Roots...)
	return out
}

func queryPieces(method string, q Query, o Opts, cache *lineCache) []piece {
	sites := make([]site, 0)
	if q.Result != nil {
		positions := map[string]int{}
		targets := map[string]map[string]bool{}
		for _, h := range q.Result.Results {
			lines := []int{h.Line}
			if (method == "callers" || method == "refs") && len(h.Lines) > 0 {
				lines = h.Lines
			}
			for _, line := range lines {
				at := h
				at.Line, at.Lines = line, nil
				if line != h.Line {
					at.Text = ""
				}
				s := newSite(at, o, cache)
				if method == "callers" || method == "refs" {
					key := fmt.Sprintf("%s\x00%d\x00%s\x00%t", s.path, s.line, s.name, s.resolved)
					if _, ok := positions[key]; !ok {
						positions[key] = len(sites)
						sites = append(sites, s)
					}
					if h.Confidence == "dispatch" && h.TargetID != "" {
						if targets[key] == nil {
							targets[key] = map[string]bool{}
						}
						targets[key][h.TargetID] = true
						sites[positions[key]].impls = len(targets[key])
					}
				} else {
					sites = append(sites, s)
				}
			}
		}
	}
	sort.SliceStable(sites, func(i, j int) bool { return sites[i].before(sites[j]) })
	defs := make([]site, 0, len(q.Defs))
	for _, h := range q.Defs {
		defs = append(defs, newSite(h, o, cache))
	}
	sort.SliceStable(defs, func(i, j int) bool { return defs[i].before(defs[j]) })

	var prod, nameOnly, tests []site
	for _, s := range sites {
		switch {
		case s.test:
			tests = append(tests, s)
		case method != "find_symbol" && !s.resolved:
			nameOnly = append(nameOnly, s)
		default:
			prod = append(prod, s)
		}
	}
	out := []piece{{full: headerLine(method, q.Name, sites, defs)}}
	out = append(out, emitSites(prod, o.IDs, "")...)
	if o.Tests == TestsShow {
		if len(tests) > 0 {
			out = append(out, piece{full: "tests:", droppable: true})
			out = append(out, emitSites(tests, o.IDs, "")...)
		}
	} else if len(tests) > 0 {
		out = append(out, testsPiece(tests))
	}
	out = append(out, emitSites(nameOnly, o.IDs, "name-only")...)
	return out
}

func headerLine(method, name string, sites, defs []site) string {
	if method == "" {
		method = "symbols"
	}
	head := method
	if name != "" {
		head += " " + name
	}
	if method != "find_symbol" {
		if label, ok := defLabel(defs); ok {
			head += " " + label
		}
	}
	files := map[string]struct{}{}
	resolved, nameOnly := 0, 0
	for _, s := range sites {
		if s.path != "" {
			files[s.path] = struct{}{}
		}
		if s.resolved {
			resolved++
		} else {
			nameOnly++
		}
	}
	noun := "site"
	if method == "find_symbol" {
		noun = "def"
	}
	head += ": " + countPhrase(len(sites), noun) + " in " + countPhrase(len(files), "file")
	if method != "find_symbol" && len(sites) > 0 {
		switch {
		case resolved > 0 && nameOnly > 0:
			head += fmt.Sprintf(" [%d resolved, %d name-only]", resolved, nameOnly)
		case nameOnly > 0:
			head += fmt.Sprintf(" [%d name-only]", nameOnly)
		default:
			head += fmt.Sprintf(" [%d resolved]", resolved)
		}
	}
	return head
}

// defLabel is the parenthetical definition, for example
// "(func internal/gitutil/branch.go:40)". Extra definitions add " +N".
func defLabel(defs []site) (string, bool) {
	var usable []site
	for _, d := range defs {
		if d.path == "" && d.line <= 0 {
			continue
		}
		usable = append(usable, d)
	}
	if len(usable) == 0 {
		return "", false
	}
	primary := usable[0]
	for _, d := range usable {
		if !d.test {
			primary = d
			break
		}
	}
	loc := primary.path
	if primary.line > 0 {
		if loc != "" {
			loc += fmt.Sprintf(":%d", primary.line)
		} else {
			loc = fmt.Sprintf("%d", primary.line)
		}
	}
	label := "(" + typeWord(primary.kind)
	if loc != "" {
		label += " " + loc
	}
	if extra := len(usable) - 1; extra > 0 {
		label += fmt.Sprintf(" +%d", extra)
	}
	return label + ")", true
}

func typeWord(t graph.NodeType) string {
	switch t {
	case graph.NodeFunction:
		return "func"
	case graph.NodeMethod:
		return "method"
	case graph.NodeTestFunction:
		return "test"
	case graph.NodeStruct:
		return "struct"
	case graph.NodeInterface:
		return "interface"
	case graph.NodeClass:
		return "class"
	case graph.NodeType_:
		return "type"
	case graph.NodeVariable:
		return "var"
	case graph.NodeConstant:
		return "const"
	case graph.NodeEnum:
		return "enum"
	case graph.NodeFile, graph.NodeTestFile:
		return "file"
	default:
		if t == "" {
			return "symbol"
		}
		return strings.ToLower(string(t))
	}
}

func testsPiece(sites []site) piece {
	files := map[string]struct{}{}
	var fileList []string
	parts := make([]string, 0, len(sites))
	for _, s := range sites {
		if s.path != "" {
			if _, seen := files[s.path]; !seen {
				fileList = append(fileList, s.path)
			}
			files[s.path] = struct{}{}
		}
		parts = append(parts, loc(s)+" "+s.name)
	}
	full := fmt.Sprintf("tests: %s in %s (%s)  --tests to list",
		countPhrase(len(sites), "site"), countPhrase(len(files), "file"), strings.Join(parts, ", "))
	// The short line drops site names and line numbers, and keeps every file.
	// A budget cut must not hide a test file the search returned.
	short := fmt.Sprintf("tests: %s in %s (%s)  --tests to list",
		countPhrase(len(sites), "site"), countPhrase(len(files), "file"), strings.Join(fileList, " "))
	return piece{full: full, short: short, sites: len(sites), rank: 2, droppable: true}
}

func emitSites(sites []site, ids bool, prefix string) []piece {
	var out []piece
	for _, group := range groupByFile(sites) {
		show, extra := group, []site(nil)
		if len(group) > HitsPerFile {
			show, extra = group[:HitsPerFile], group[HitsPerFile:]
		}
		for _, s := range show {
			full := formatHit(s, ids, prefix, true)
			short := formatHit(s, ids, prefix, false)
			rank := 0
			if short != full {
				rank = 1
			}
			out = append(out, piece{full: full, short: short, sites: 1, rank: rank, droppable: true})
		}
		if len(extra) > 0 {
			out = append(out, piece{full: collapseLine(extra, ids), sites: len(extra), droppable: true})
		}
	}
	return out
}

func groupByFile(sites []site) [][]site {
	var groups [][]site
	for _, s := range sites {
		if len(groups) == 0 || groups[len(groups)-1][0].path != s.path {
			groups = append(groups, []site{s})
			continue
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], s)
	}
	return groups
}

func collapseLine(extra []site, ids bool) string {
	dir := ""
	if len(extra) > 0 {
		dir = extra[0].dir
	}
	locs := make([]string, len(extra))
	for i, s := range extra {
		locs[i] = loc(s)
		if ids && s.id != "" {
			locs[i] += " " + s.id
		}
	}
	body := strings.Join(locs, " ")
	if dir == "" || dir == "." {
		return fmt.Sprintf("  … +%d (%s)", len(extra), body)
	}
	return fmt.Sprintf("  … +%d in %s (%s)", len(extra), dir, body)
}

func formatHit(s site, ids bool, prefix string, withText bool) string {
	var b strings.Builder
	if prefix != "" {
		b.WriteString(prefix)
		b.WriteString(": ")
	}
	b.WriteString(loc(s))
	if s.name != "" {
		b.WriteString("  ")
		b.WriteString(s.name)
	}
	if s.impls > 0 {
		fmt.Fprintf(&b, " -> %d impls", s.impls)
	}
	if ids && s.id != "" {
		b.WriteString("  ")
		b.WriteString(s.id)
	}
	if withText && s.text != "" {
		b.WriteString("  ")
		b.WriteString(s.text)
	}
	return b.String()
}

func loc(s site) string {
	if s.line > 0 && s.path != "" {
		return fmt.Sprintf("%s:%d", s.path, s.line)
	}
	if s.path != "" {
		return s.path
	}
	if s.line > 0 {
		return fmt.Sprintf(":%d", s.line)
	}
	return "?"
}

func countPhrase(n int, singular string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %ss", n, singular)
}

// fit keeps the text within budget characters. Source excerpts go first,
// then the test location list, and only then whole lines. The header stays.
// Every site that remains is still named by path and line.
func fit(pieces []piece, budget, limit int, truncated bool) string {
	mode := make([]int, len(pieces)) // 0 full, 1 short, 2 dropped
	for {
		text := compose(pieces, mode, budget, limit, truncated)
		if utf8.RuneCountInString(text) <= budget {
			return text
		}
		if i := lastMode(pieces, mode, 1); i >= 0 {
			mode[i] = 1
			continue
		}
		if i := lastMode(pieces, mode, 2); i >= 0 {
			mode[i] = 1
			continue
		}
		if i := lastDroppable(pieces, mode); i >= 0 {
			mode[i] = 2
			continue
		}
		return text
	}
}

func lastMode(pieces []piece, mode []int, rank int) int {
	for i := len(pieces) - 1; i >= 0; i-- {
		if mode[i] != 0 || pieces[i].rank != rank {
			continue
		}
		if pieces[i].short != "" && pieces[i].short != pieces[i].full {
			return i
		}
	}
	return -1
}

func lastDroppable(pieces []piece, mode []int) int {
	for i := len(pieces) - 1; i >= 0; i-- {
		if mode[i] != 2 && pieces[i].droppable {
			return i
		}
	}
	return -1
}

func compose(pieces []piece, mode []int, budget, limit int, truncated bool) string {
	omitted := 0
	var lines []string
	for i, p := range pieces {
		if mode[i] == 2 {
			omitted += p.sites
			continue
		}
		// Rank 2 is the collapsed test list. Its short form keeps the counts
		// and drops locations, so those sites count as not shown.
		if mode[i] == 1 && p.rank >= 2 {
			omitted += p.sites
		}
		line := p.full
		if mode[i] == 1 && p.short != "" {
			line = p.short
		}
		if line == "" {
			continue
		}
		lines = append(lines, line)
	}
	if omitted > 0 || truncated {
		lines = append(lines, overflowLine(omitted, limit, budget))
	}
	return strings.Join(lines, "\n") + "\n"
}

func overflowLine(omitted, limit, budget int) string {
	tail := fmt.Sprintf("--limit %d or --budget %d", suggestLimit(limit), suggestBudget(budget))
	if omitted > 0 {
		return fmt.Sprintf("+%d more: %s", omitted, tail)
	}
	return "+more: " + tail
}

func suggestLimit(limit int) int {
	if limit <= 0 {
		limit = 20
	}
	next := limit * 2
	if next < 50 {
		next = 50
	}
	if next > 200 {
		next = 200
	}
	return next
}

func suggestBudget(budget int) int {
	if budget <= 0 {
		budget = DefaultBudget
	}
	next := budget * 4
	if next < 8000 {
		next = 8000
	}
	return next
}

type site struct {
	path, dir, name, text, id string
	line                      int
	impls                     int
	kind                      graph.NodeType
	service                   string
	test, resolved            bool
}

func (s site) before(o site) bool {
	if s.test != o.test {
		return !s.test
	}
	if s.service != o.service {
		return s.service < o.service
	}
	if s.path != o.path {
		return s.path < o.path
	}
	if s.line != o.line {
		return s.line < o.line
	}
	if s.name != o.name {
		return s.name < o.name
	}
	return s.id < o.id
}

func newSite(h search.SymbolHit, o Opts, cache *lineCache) site {
	path := displayPath(h.FilePath, o.roots())
	line := h.Line
	if line <= 0 && len(h.Lines) > 0 {
		line = h.Lines[0]
	}
	text := trimSource(h.Text)
	if text == "" {
		text = trimSource(cache.get(h.FilePath, line))
	}
	name := h.Name
	if name == "" {
		name = h.QualifiedName
	}
	s := site{
		path: path, name: name, text: text, id: h.ID, line: line,
		kind: h.Type, resolved: h.Resolved, test: isTest(h.Type, path),
	}
	s.dir = filepath.ToSlash(filepath.Dir(path))
	s.service = serviceKey(path)
	return s
}

// serviceKey is the first path component. A file at the repo root uses its
// own name so it sorts among the top-level names rather than before them.
// Within a service, callers sort by the full path and then the line.
func serviceKey(path string) string {
	var parts []string
	for _, p := range strings.Split(filepath.ToSlash(path), "/") {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return parts[0]
}

// isTest classifies the repo-relative display path. An absolute path is
// relativized before this runs, so a parent directory of the repository
// named test, tests, or testing does not mark the file as a test.
func isTest(kind graph.NodeType, display string) bool {
	if kind == graph.NodeTestFunction || kind == graph.NodeTestFile {
		return true
	}
	path := strings.ToLower(filepath.ToSlash(display))
	base := path
	if i := strings.LastIndex(path, "/"); i >= 0 {
		base = path[i+1:]
	}
	switch {
	case strings.HasSuffix(base, "_test.go"), strings.HasSuffix(base, "_test.py"),
		strings.HasSuffix(base, "_test.rs"), strings.HasSuffix(base, "_test.rb"),
		strings.HasSuffix(base, "_test.exs"), strings.HasSuffix(base, "_spec.rb"):
		return true
	case strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py"):
		return true
	case strings.Contains(base, ".test."), strings.Contains(base, ".spec."):
		return true
	}
	for _, part := range strings.Split(path, "/") {
		switch part {
		case "test", "tests", "__tests__", "testing":
			return true
		}
	}
	return false
}

func trimSource(s string) string {
	if s == "" {
		return ""
	}
	s = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\n", " ", "\t", " ").Replace(s)
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > SourceLimit {
		r = r[:SourceLimit]
	}
	return string(r)
}
