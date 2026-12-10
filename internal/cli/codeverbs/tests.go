package codeverbs

import (
	"context"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

const (
	maxTestTargets     = 20
	maxTestNodeFetches = 150
	maxTestRefsPerName = 50
)

func init() {
	register("tests", "Find Tests edges, test callers and explicitly labelled name-based test candidates", handler("tests", testsView))
}

type testRefStore interface {
	ReferencesTo(context.Context, string) ([]embedded.FileIndexEntry, error)
}

func isTest(n *graph.Node) bool {
	if n == nil {
		return false
	}
	if n.Type == graph.NodeTestFunction || n.Type == graph.NodeTestFile {
		return true
	}
	return isTestFilePath(n.FilePath)
}

func isTestFilePath(path string) bool {
	if path == "" {
		return false
	}
	p := filepath.ToSlash(path)
	base := filepath.Base(p)
	low := strings.ToLower(base)
	switch {
	case strings.HasSuffix(low, "_test.go"),
		strings.HasPrefix(low, "test_") && strings.HasSuffix(low, ".py"),
		strings.HasSuffix(low, "_test.py"),
		strings.Contains(low, ".test."),
		strings.Contains(low, ".spec."),
		strings.HasSuffix(low, "_spec.rb"),
		strings.HasSuffix(low, "_test.rb"),
		strings.HasPrefix(low, "test_") && strings.HasSuffix(low, ".rb"),
		strings.HasSuffix(low, "_test.rs"),
		strings.HasPrefix(low, "test_") && strings.HasSuffix(low, ".rs"):
		return true
	case strings.HasSuffix(base, ".java"):
		stem := strings.TrimSuffix(base, ".java")
		if strings.HasSuffix(stem, "Test") || strings.HasSuffix(stem, "Tests") ||
			strings.HasPrefix(stem, "Test") || strings.HasSuffix(stem, "IT") {
			return true
		}
	case strings.HasSuffix(base, ".cs"):
		stem := strings.TrimSuffix(base, ".cs")
		if strings.HasSuffix(stem, "Test") || strings.HasSuffix(stem, "Tests") ||
			strings.HasPrefix(stem, "Test") {
			return true
		}
	}
	for _, seg := range strings.Split(strings.ToLower(p), "/") {
		switch seg {
		case "test", "tests", "__tests__", "spec", "specs", "testing", "testdata":
			return true
		}
	}
	return false
}

func testsView(ctx context.Context, s graph.Store, nodes []*graph.Node, r Request, name string) (Entry, error) {
	targets := definitions(nodes, name, r.In)
	for _, n := range nodes {
		if n.FilePath == name && (r.In == "" || under(n.FilePath, r.In)) {
			targets = append(targets, n)
		}
	}
	if len(targets) == 0 && (r.In == "" || under(name, r.In)) {
		if fileNodes, err := s.QueryNodes(ctx, graph.NodeFilter{FilePath: name}); err == nil {
			targets = append(targets, fileNodes...)
		}
	}
	hits, e := findTestsForTargets(ctx, s, targets)
	if e != nil {
		return Entry{}, e
	}
	entry := Entry{Target: name, Total: len(hits)}
	for _, h := range hits {
		entry.Files = append(entry.Files, h.FilePath)
	}
	entry.Sections = []Section{section("tests", hits, r.Limit)}
	return entry, nil
}

// testHits preserves the package-internal signature used by explain.go while
// delegating to the index-backed helper that does not depend on the full slice.
func testHits(ctx context.Context, s graph.Store, _ []*graph.Node, targets []*graph.Node) ([]search.SymbolHit, error) {
	return findTestsForTargets(ctx, s, targets)
}

// findTestsForTargets discovers tests covering targets using strictly bounded
// indexed lookups (GetEdges, GetNode, ReferencesTo, and QueryNodes by FilePath)
// without depending on a full-graph node slice.
func findTestsForTargets(ctx context.Context, s graph.Store, targets []*graph.Node) ([]search.SymbolHit, error) {
	targets = selectTestTargets(targets, maxTestTargets)
	if len(targets) == 0 {
		return nil, nil
	}

	found := map[string]search.SymbolHit{}
	filesWithSymbolHit := map[string]bool{}
	fileLevelHits := map[string]search.SymbolHit{} // keyed by test FilePath

	nodeCache := map[string]*graph.Node{}
	for _, t := range targets {
		if t != nil && t.ID != "" {
			nodeCache[t.ID] = t
		}
	}
	nodeFetches := 0
	getNode := func(id string) *graph.Node {
		if id == "" {
			return nil
		}
		if n, ok := nodeCache[id]; ok {
			return n
		}
		if nodeFetches >= maxTestNodeFetches {
			return nil
		}
		nodeFetches++
		n, err := s.GetNode(ctx, id)
		if err != nil || n == nil || n.ID == "" {
			nodeCache[id] = nil
			return nil
		}
		nodeCache[id] = n
		return n
	}

	recordHit := func(n *graph.Node, via, conf string, resolved bool) {
		if n == nil || n.ID == "" {
			return
		}
		if _, exists := found[n.ID]; exists {
			return
		}
		h := hit(n)
		h.Via = via
		h.Confidence = conf
		h.Resolved = resolved
		found[n.ID] = h
		if n.FilePath != "" && n.Type != graph.NodeTestFile && n.Type != graph.NodeFile {
			filesWithSymbolHit[n.FilePath] = true
		}
	}
	recordFileLevel := func(n *graph.Node, via, conf string, resolved bool) {
		if n == nil || n.FilePath == "" {
			return
		}
		if _, exists := fileLevelHits[n.FilePath]; exists {
			return
		}
		h := hit(n)
		h.Via = via
		h.Confidence = conf
		h.Resolved = resolved
		fileLevelHits[n.FilePath] = h
	}

	// 1. Direct incoming EdgeCalls and EdgeTests on each target.
	// EdgeCalls is checked first so a concrete call edge takes precedence
	// over a heuristic EdgeTests edge when both point to the same target.
	for _, target := range targets {
		for _, typ := range []graph.EdgeType{graph.EdgeCalls, graph.EdgeTests} {
			edges, err := s.GetEdges(ctx, target.ID, typ)
			if err != nil {
				return nil, err
			}
			for _, edge := range edges {
				if edge.TargetID != target.ID {
					continue
				}
				src := getNode(edge.SourceID)
				if src == nil || !isTest(src) {
					continue
				}
				conf := edge.Properties["confidence"]
				if conf == "" {
					conf = "static"
				}
				recordHit(src, string(typ), conf, true)
			}
		}
	}

	// 2. Indexed ReferencesTo from test files (catches dynamic Python/TS/Go
	// test references even without a statically resolved EdgeCalls edge).
	refOnlyFiles := map[string]bool{}
	if idx, ok := s.(testRefStore); ok {
		seenRefName := map[string]bool{}
		for _, target := range targets {
			if !symbol(target) {
				continue
			}
			for _, qName := range []string{target.Name, target.QualifiedName} {
				if qName == "" || seenRefName[qName] {
					continue
				}
				seenRefName[qName] = true
				refs, err := idx.ReferencesTo(ctx, qName)
				if err != nil {
					continue
				}
				taken := 0
				for _, e := range refs {
					if taken >= maxTestRefsPerName {
						break
					}
					if !isTestFilePath(e.FilePath) {
						continue
					}
					taken++
					conf := "low"
					if e.Kind == "call" {
						conf = "medium"
					}
					if src := getNode(e.NodeID); src != nil && isTest(src) {
						recordHit(src, "reference", conf, false)
					} else if e.FilePath != "" {
						refOnlyFiles[e.FilePath] = true
					}
				}
			}
		}
	}

	// 3. File-level EdgeTests on each target's containing NodeFile.
	checkedTargetFiles := map[string]bool{}
	var targetFiles []string
	for _, target := range targets {
		if target.FilePath == "" || checkedTargetFiles[target.FilePath] {
			continue
		}
		checkedTargetFiles[target.FilePath] = true
		targetFiles = append(targetFiles, target.FilePath)
		if target.Type == graph.NodeFile || target.Type == graph.NodeTestFile {
			continue
		}
		fileNodes, err := s.QueryNodes(ctx, graph.NodeFilter{FilePath: target.FilePath, Type: graph.NodeFile})
		if err != nil {
			return nil, err
		}
		for _, fn := range fileNodes {
			edges, err := s.GetEdges(ctx, fn.ID, graph.EdgeTests)
			if err != nil {
				return nil, err
			}
			for _, edge := range edges {
				if edge.TargetID != fn.ID {
					continue
				}
				src := getNode(edge.SourceID)
				if src == nil || !isTest(src) {
					continue
				}
				conf := edge.Properties["confidence"]
				if conf == "" {
					conf = "static"
				}
				recordFileLevel(src, string(graph.EdgeTests), conf, true)
			}
		}
	}

	// 4. Bounded cross-directory & same-directory candidate test path lookup
	// via exact QueryNodes(FilePath: ...) index probes.
	candidateNodes, err := lookupCandidateTestNodes(ctx, s, targetFiles)
	if err != nil {
		return nil, err
	}
	nameSymHits, nameFileHits := matchTestsByName(targets, candidateNodes)
	for _, h := range nameSymHits {
		if _, exists := found[h.ID]; !exists {
			found[h.ID] = h
			if h.FilePath != "" && h.Type != graph.NodeTestFile && h.Type != graph.NodeFile {
				filesWithSymbolHit[h.FilePath] = true
			}
		}
	}
	for _, h := range nameFileHits {
		if h.FilePath == "" {
			continue
		}
		if _, exists := fileLevelHits[h.FilePath]; !exists {
			fileLevelHits[h.FilePath] = h
		}
	}

	// Resolve reference-only test files (when ReferencesTo had no enclosing NodeID).
	for fp := range refOnlyFiles {
		if filesWithSymbolHit[fp] {
			continue
		}
		if _, exists := fileLevelHits[fp]; exists {
			continue
		}
		nodes, err := s.QueryNodes(ctx, graph.NodeFilter{FilePath: fp})
		if err != nil {
			continue
		}
		if best := pickFileNode(nodes); best != nil {
			recordFileLevel(best, "reference", "low", false)
		}
	}

	// 5. Emit file-level hits only for test files that do not already have a
	// symbol-level hit, avoiding duplicate noise when TestFoo is already found.
	for fp, h := range fileLevelHits {
		if filesWithSymbolHit[fp] {
			continue
		}
		if _, exists := found[h.ID]; !exists {
			found[h.ID] = h
		}
	}

	hits := make([]search.SymbolHit, 0, len(found))
	for _, h := range found {
		hits = append(hits, h)
	}
	return hits, nil
}

func selectTestTargets(targets []*graph.Node, limit int) []*graph.Node {
	var nonTest, rest []*graph.Node
	seen := map[string]bool{}
	for _, t := range targets {
		if t == nil || t.ID == "" || seen[t.ID] {
			continue
		}
		seen[t.ID] = true
		if isTest(t) {
			rest = append(rest, t)
		} else {
			nonTest = append(nonTest, t)
		}
	}
	out := append(nonTest, rest...)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func pickFileNode(nodes []*graph.Node) *graph.Node {
	var fallback *graph.Node
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if n.Type == graph.NodeTestFile || n.Type == graph.NodeFile {
			return n
		}
		if fallback == nil && isTest(n) {
			fallback = n
		}
	}
	return fallback
}

// lookupCandidateTestNodes probes candidate same-directory and mirrored
// cross-directory test file paths via exact FilePath index queries.
func lookupCandidateTestNodes(ctx context.Context, s graph.Store, targetFiles []string) ([]*graph.Node, error) {
	seenPath := map[string]bool{}
	var paths []string
	for _, tf := range targetFiles {
		for _, cand := range candidateTestPaths(tf) {
			if cand == "" || cand == tf || seenPath[cand] {
				continue
			}
			seenPath[cand] = true
			paths = append(paths, cand)
		}
	}
	var out []*graph.Node
	seenNode := map[string]bool{}
	for _, p := range paths {
		nodes, err := s.QueryNodes(ctx, graph.NodeFilter{FilePath: p})
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			if n == nil || n.ID == "" || seenNode[n.ID] || !isTest(n) {
				continue
			}
			seenNode[n.ID] = true
			out = append(out, n)
		}
	}
	return out, nil
}

// candidateTestPaths derives a small, language-aware set of candidate test
// file paths for a source file across same-directory, nested test folders,
// and mirrored top-level/package test trees.
func candidateTestPaths(srcPath string) []string {
	if srcPath == "" || isTestFilePath(srcPath) {
		return nil
	}
	p := filepath.ToSlash(filepath.Clean(srcPath))
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		return nil
	}

	var testBases []string
	switch strings.ToLower(ext) {
	case ".go":
		testBases = []string{stem + "_test.go"}
	case ".py":
		testBases = []string{"test_" + stem + ".py", stem + "_test.py"}
	case ".ts", ".tsx":
		testBases = []string{stem + ".test" + ext, stem + ".spec" + ext}
		if strings.ToLower(ext) == ".tsx" {
			testBases = append(testBases, stem+".test.ts", stem+".spec.ts")
		}
	case ".js", ".jsx", ".mjs", ".cjs":
		testBases = []string{stem + ".test" + ext, stem + ".spec" + ext}
	case ".rb":
		testBases = []string{stem + "_spec.rb", stem + "_test.rb", "test_" + stem + ".rb"}
	case ".java":
		testBases = []string{stem + "Test.java", stem + "Tests.java", "Test" + stem + ".java", stem + "IT.java"}
	case ".cs":
		testBases = []string{stem + "Test.cs", stem + "Tests.cs", "Test" + stem + ".cs"}
	case ".rs":
		testBases = []string{"test_" + stem + ".rs", stem + "_test.rs"}
	default:
		return nil
	}

	var dirs []string
	seenDir := map[string]bool{}
	addDir := func(d string) {
		d = filepath.ToSlash(filepath.Clean(d))
		if !seenDir[d] {
			seenDir[d] = true
			dirs = append(dirs, d)
		}
	}
	addDir(dir)

	switch strings.ToLower(ext) {
	case ".go":
		// Go tests live alongside source files in the same directory.
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		addDir(joinSlash(dir, "__tests__"))
		addDir(joinSlash(dir, "tests"))
		for _, mirror := range mirrorTestDirs(dir, []string{"__tests__", "tests", "test"}) {
			addDir(mirror)
		}
	case ".py":
		addDir(joinSlash(dir, "tests"))
		for _, mirror := range mirrorTestDirs(dir, []string{"tests", "test"}) {
			addDir(mirror)
		}
		addDir("tests")
	case ".rb":
		for _, mirror := range mirrorTestDirs(dir, []string{"spec", "test"}) {
			addDir(mirror)
		}
		addDir("spec")
	case ".java":
		if strings.Contains("/"+dir+"/", "/src/main/") {
			addDir(strings.TrimPrefix(strings.Replace("/"+dir+"/", "/src/main/", "/src/test/", 1), "/"))
		}
	case ".rs":
		for _, mirror := range mirrorTestDirs(dir, []string{"tests"}) {
			addDir(mirror)
		}
		addDir("tests")
	}

	var out []string
	for _, d := range dirs {
		for _, b := range testBases {
			out = append(out, joinSlash(d, b))
		}
	}
	return out
}

func joinSlash(dir, elem string) string {
	if dir == "" || dir == "." {
		return elem
	}
	return strings.TrimSuffix(dir, "/") + "/" + elem
}

// mirrorTestDirs builds mirrored test directories for common repo layouts
// (e.g. src/a/b -> tests/a/b, svc/src/a -> svc/tests/a, app/a -> tests/a,
// pkg/a -> tests/pkg/a, pkg/a -> pkg/tests).
func mirrorTestDirs(dir string, testRoots []string) []string {
	if dir == "" || dir == "." {
		return testRoots
	}
	segs := strings.Split(dir, "/")
	var out []string
	// 1. Replace an existing source root segment (src, app, lib) with each test root.
	for i, seg := range segs {
		switch seg {
		case "src", "app", "lib":
			for _, tr := range testRoots {
				cp := append([]string{}, segs...)
				cp[i] = tr
				out = append(out, strings.Join(cp, "/"))
			}
		}
	}
	// 2. Prepend test root to dir, and replace top-level segment if depth >= 2.
	for _, tr := range testRoots {
		out = append(out, tr+"/"+dir)
		if len(segs) >= 2 {
			out = append(out, tr+"/"+strings.Join(segs[1:], "/"))
			// Package-local tests directory: svc/pkg/sub -> svc/tests/sub and svc/tests
			out = append(out, segs[0]+"/"+tr+"/"+strings.Join(segs[1:], "/"))
			out = append(out, segs[0]+"/"+tr)
		}
	}
	return out
}

// matchTestsByName matches target symbols and files against a pre-collected
// slice of candidate test nodes without touching the graph store.
// It returns symbol-level hits and file-level fallback hits separately.
func matchTestsByName(targets, candidateTests []*graph.Node) (symbolHits, fileHits []search.SymbolHit) {
	seenSym := map[string]bool{}
	seenFile := map[string]bool{}
	for _, target := range targets {
		if target == nil {
			continue
		}
		isFileTarget := target.Type == graph.NodeFile || target.Type == graph.NodeTestFile
		for _, n := range candidateTests {
			if n == nil || !isTest(n) {
				continue
			}
			if symbol(n) && symbol(target) && testNameMatchesSymbol(n, target) {
				if !seenSym[n.ID] {
					seenSym[n.ID] = true
					h := hit(n)
					h.Via = "name"
					h.Confidence = "low"
					h.Resolved = false
					symbolHits = append(symbolHits, h)
				}
				continue
			}
			if target.FilePath != "" && testFileMatchesSourceFile(n.FilePath, target.FilePath) {
				if isFileTarget {
					if !seenSym[n.ID] {
						seenSym[n.ID] = true
						h := hit(n)
						h.Via = "name"
						h.Confidence = "low"
						h.Resolved = false
						symbolHits = append(symbolHits, h)
					}
				} else if (n.Type == graph.NodeTestFile || n.Type == graph.NodeFile) && !seenFile[n.FilePath] {
					seenFile[n.FilePath] = true
					h := hit(n)
					h.Via = "file"
					h.Confidence = "low"
					h.Resolved = false
					fileHits = append(fileHits, h)
				}
			}
		}
	}
	return symbolHits, fileHits
}

func testNameMatchesSymbol(testNode, target *graph.Node) bool {
	if testNode == nil || target == nil || target.Name == "" {
		return false
	}
	targetCanon := canonicalTestIdent(target.Name)
	for _, prefix := range []string{"Test", "Benchmark", "Example", "Fuzz", "test_", "test"} {
		if !strings.HasPrefix(testNode.Name, prefix) {
			continue
		}
		rest := strings.TrimPrefix(testNode.Name, prefix)
		if rest == "" {
			continue
		}
		candidates := append(strings.Split(rest, "_"), rest, strings.ReplaceAll(rest, "_", "."))
		for _, candidate := range candidates {
			if strings.EqualFold(candidate, target.Name) || strings.EqualFold(candidate, target.QualifiedName) {
				return true
			}
			if len(targetCanon) >= 4 && canonicalTestIdent(candidate) == targetCanon {
				return true
			}
		}
	}
	// TypeScript/JavaScript describe("UserService") or it("handles CreateInvoice").
	if testNode.Type == graph.NodeTestFunction && strings.ContainsAny(testNode.Name, " \t:/-") {
		for _, tok := range strings.FieldsFunc(testNode.Name, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
		}) {
			if strings.EqualFold(tok, target.Name) {
				return true
			}
			if len(targetCanon) >= 4 && canonicalTestIdent(tok) == targetCanon {
				return true
			}
		}
	}
	return false
}

func testFileMatchesSourceFile(testPath, srcPath string) bool {
	if testPath == "" || srcPath == "" {
		return false
	}
	srcBase := filepath.Base(filepath.ToSlash(srcPath))
	testBase := filepath.Base(filepath.ToSlash(testPath))
	ext := filepath.Ext(testBase)
	stem := strings.TrimSuffix(testBase, ext)
	lowExt := strings.ToLower(ext)

	switch lowExt {
	case ".go":
		return strings.TrimSuffix(stem, "_test")+ext == srcBase
	case ".py":
		if strings.HasPrefix(stem, "test_") && strings.TrimPrefix(stem, "test_")+ext == srcBase {
			return true
		}
		return strings.TrimSuffix(stem, "_test")+ext == srcBase
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		for _, marker := range []string{".test", ".spec"} {
			if strings.HasSuffix(strings.ToLower(stem), marker) {
				baseStem := stem[:len(stem)-len(marker)]
				if baseStem+ext == srcBase {
					return true
				}
				// foo.test.ts matching foo.tsx
				if strings.TrimSuffix(srcBase, filepath.Ext(srcBase)) == baseStem {
					return true
				}
			}
		}
		return false
	case ".rb":
		for _, suf := range []string{"_spec", "_test"} {
			if strings.HasSuffix(stem, suf) && strings.TrimSuffix(stem, suf)+ext == srcBase {
				return true
			}
		}
		return strings.HasPrefix(stem, "test_") && strings.TrimPrefix(stem, "test_")+ext == srcBase
	case ".java", ".cs":
		for _, suf := range []string{"Tests", "Test", "IT"} {
			if strings.HasSuffix(stem, suf) && strings.TrimSuffix(stem, suf)+ext == srcBase {
				return true
			}
		}
		return strings.HasPrefix(stem, "Test") && strings.TrimPrefix(stem, "Test")+ext == srcBase
	default:
		base := strings.TrimPrefix(testBase, "test_")
		base = strings.ReplaceAll(base, "_test.", ".")
		base = strings.ReplaceAll(base, ".test.", ".")
		base = strings.ReplaceAll(base, ".spec.", ".")
		return base == srcBase
	}
}

func canonicalTestIdent(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}
