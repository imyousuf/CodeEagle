package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/spf13/cobra"
)

// whereRRFK is the reciprocal-rank constant from the ranking plan. Rank 1 on
// one list contributes 1/61. The same constant is used for BM25 fusion inside
// search.
const whereRRFK = 60

// whereVectorWeight is the vector list's share when a query names a document.
// The keyword list weighs 1. Ordinary where questions do not add this share
// to documentation nodes at all.
const whereVectorWeight = 0.25

// whereTailSlots is how many of the printed files vectors may replace.
// The files above them stay in keyword order, so a nearest document section
// cannot pass the keyword winner. Keyword recall@10 already keeps the right
// file near the top; vectors only refill the tail and extend it.
const whereTailSlots = 3

const whereDefaultLimit = 10

// WhereRequest is the where verb. Fresh keeps the JSON name dispatchCodeVerb
// already inspects. Text is the default; json keeps a structured object.
type WhereRequest struct {
	Question string `json:"question,omitempty"`
	Target   string `json:"target,omitempty"`
	JSON     bool   `json:"json,omitempty"`
	Fresh    bool   `json:"fresh,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

// WhereHit is one ranked symbol. Text prints path, line, type, name and the
// first doc line. The id stays in JSON only.
type WhereHit struct {
	ID       string `json:"id,omitempty"`
	FilePath string `json:"file_path"`
	Line     int    `json:"line,omitempty"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Doc      string `json:"doc,omitempty"`
}

// WhereResult is the structured payload. Stamp fills the snapshot fields.
type WhereResult struct {
	Method            string     `json:"method"`
	View              string     `json:"view"`
	Generation        uint64     `json:"generation"`
	PendingEmbeddings int        `json:"pending_embeddings"`
	Query             string     `json:"query"`
	Hits              []WhereHit `json:"hits"`
}

func init() {
	Register(Verb{
		Name:   "where",
		Op:     "where",
		CLI:    whereCommand,
		MCP:    whereTool{},
		Handle: handleWhere,
	})
}

type silentVectors struct{}

func (silentVectors) Search(context.Context, string, int) ([]search.Hit, error) { return nil, nil }
func (silentVectors) StaleInLastSearch() int                                    { return 0 }
func (silentVectors) KeywordOnly() bool                                         { return true }

func callWhere(ctx context.Context, r WhereRequest) (json.RawMessage, error) {
	d, ok := ctx.Value(dispatchKey{}).(Dispatch)
	if !ok {
		return nil, fmt.Errorf("code verb dispatcher unavailable")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return d(ctx, "where", b)
}

func whereCommand() *cobra.Command {
	var r WhereRequest
	cmd := &cobra.Command{
		Use:   "where <question>",
		Short: "Where a behavior lives: one line per symbol, path:line, type and name",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r.Question = strings.Join(args, " ")
			data, err := callWhere(cmd.Context(), r)
			if err != nil {
				return err
			}
			return renderWhere(cmd.OutOrStdout(), data, r.JSON)
		},
	}
	cmd.Flags().BoolVar(&r.JSON, "json", false, "print structured JSON")
	cmd.Flags().BoolVar(&r.Fresh, "fresh", false, "index latest changes before answering")
	cmd.Flags().IntVar(&r.Limit, "limit", whereDefaultLimit, "maximum symbols to print")
	return cmd
}

type whereTool struct{}

func (whereTool) Name() string { return "where" }

func (whereTool) Description() string {
	return "Where a behavior lives in the indexed code: up to 10 symbols, one line each with path:line, type and name. Use instead of grep for a where question."
}

func (whereTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"question": map[string]any{"type": "string", "description": "Where question, in ordinary words or with an identifier"},
			"target":   map[string]any{"type": "string", "description": "Same as question, for callers that pass a target"},
			"json":     map[string]any{"type": "boolean", "description": "Return structured JSON"},
			"fresh":    map[string]any{"type": "boolean", "description": "Index latest changes before answering"},
			"limit":    map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "description": "Maximum symbols (default 10)"},
		},
		"anyOf": []any{
			map[string]any{"required": []string{"question"}},
			map[string]any{"required": []string{"target"}},
		},
	}
}

func (whereTool) Execute(ctx context.Context, args map[string]any) (string, bool) {
	b, err := json.Marshal(args)
	if err != nil {
		return err.Error(), false
	}
	var r WhereRequest
	if err := json.Unmarshal(b, &r); err != nil {
		return err.Error(), false
	}
	data, err := callWhere(ctx, r)
	if err != nil {
		return err.Error(), false
	}
	var out bytes.Buffer
	if err := renderWhere(&out, data, r.JSON); err != nil {
		return err.Error(), false
	}
	return out.String(), true
}

func handleWhere(ctx context.Context, s graph.Store, payload json.RawMessage) (json.RawMessage, error) {
	var r WhereRequest
	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, err
	}
	q := strings.TrimSpace(r.Question)
	if q == "" {
		q = strings.TrimSpace(r.Target)
	}
	if q == "" {
		return nil, fmt.Errorf("question is required")
	}
	limit := r.Limit
	if limit == 0 {
		limit = whereDefaultLimit
	}
	if limit < 1 || limit > 50 {
		return nil, fmt.Errorf("limit must be 1..50")
	}
	// Ask for a deeper page, then keep two hits per file. The kit already
	// trims to Limit, so the cap has to see more than the ten lines we print.
	fetch := limit * 4
	if fetch < 40 {
		fetch = 40
	}
	// Keyword and BM25 ranking stay on the silent index. Vectors, when the
	// daemon attached one, may refill the tail of that list. An embed
	// failure or an empty index leaves the keyword list as the whole answer.
	hybrid, err := search.Hybrid(search.WithWhere(ctx), s, silentVectors{}, q, search.HybridOptions{Limit: fetch})
	if err != nil {
		return nil, err
	}
	view, _ := ctx.Value(viewKey{}).(View)
	fused := hybrid.Results
	if view.Vectors != nil {
		if hits, vErr := view.Vectors.Search(ctx, q, fetch); vErr == nil {
			fused = fuseWhereRanks(hybrid.Results, hits, q, limit)
		}
	}
	result := WhereResult{Method: "where", Query: q, Hits: selectWhereHits(fused, limit, view.Roots)}
	return json.Marshal(result)
}

// selectWhereHits keeps at most two hits from one file and fills the limit
// with a different file before a second hit from one already shown. The first
// lines are then ten files when the ranking has them, which is the list
// recall@10 reads.
func selectWhereHits(fused []search.Hit, limit int, roots []string) []WhereHit {
	type item struct {
		h    search.Hit
		path string
	}
	var items []item
	seenNode := map[string]bool{}
	for _, h := range fused {
		if h.Node == nil || h.Node.ID == "" || seenNode[h.Node.ID] {
			continue
		}
		seenNode[h.Node.ID] = true
		path := search.RelativePath(h.Node.FilePath, roots)
		if path == "" {
			path = h.Node.FilePath
		}
		items = append(items, item{h, path})
	}
	var out []WhereHit
	taken := map[string]bool{}
	perFile := map[string]int{}
	pass := func(maxPer int) {
		for _, it := range items {
			if len(out) >= limit {
				return
			}
			if taken[it.h.Node.ID] {
				continue
			}
			if it.path != "" && perFile[it.path] >= maxPer {
				continue
			}
			taken[it.h.Node.ID] = true
			if it.path != "" {
				perFile[it.path]++
			}
			out = append(out, WhereHit{
				ID:       it.h.Node.ID,
				FilePath: it.path,
				Line:     it.h.Node.Line,
				Type:     string(it.h.Node.Type),
				Name:     it.h.Node.Name,
				Doc:      firstDocLine(it.h.Node.DocComment),
			})
		}
	}
	pass(1)
	pass(2)
	return out
}

// fuseWhereRanks merges a keyword list with a vector list.
//
// Equal reciprocal-rank fusion promoted documentation sections that were
// near in embedding space over the code symbol keyword rank already had
// first. For a where question the vector list is reordered so code symbols
// come before Document and section nodes, and only those code symbols may
// refill the last slots of the top limit or extend the list. The files above
// that tail stay in keyword order. At most two documentation files remain
// in the top limit unless the query names a doc; a named doc uses a
// down-weighted reciprocal rank and skips the cap.
//
// No vector hits leaves the keyword order untouched.
func fuseWhereRanks(keyword, vectors []search.Hit, query string, limit int) []search.Hit {
	base := uniqueHits(keyword)
	vecs := uniqueHits(vectors)
	if len(vecs) == 0 {
		return base
	}
	if limit <= 0 {
		limit = whereDefaultLimit
	}
	if queryNamesDoc(query) {
		return rrfFuse(base, vecs, whereVectorWeight)
	}
	files, groups := groupHits(base)
	allowTests := search.QueryAsksTests(query)
	vecs = codeFirst(vecs, allowTests)
	files = extendFileTail(files, groups, vecs, limit, allowTests)
	if search.QueryAsksCodeWithTests(query) {
		files = capMixedTestFiles(files, groups, limit)
	}
	files = capDocFiles(files, groups, limit)
	return flattenGroups(files, groups)
}

type hitGroup struct {
	hits []search.Hit
	doc  bool
	test bool
}

func uniqueHits(hits []search.Hit) []search.Hit {
	var out []search.Hit
	seen := map[string]bool{}
	for _, h := range hits {
		if h.Node == nil || h.Node.ID == "" || seen[h.Node.ID] {
			continue
		}
		seen[h.Node.ID] = true
		out = append(out, h)
	}
	return out
}

func fileKey(n *graph.Node) string {
	if n == nil {
		return ""
	}
	if n.FilePath != "" {
		return "p:" + n.FilePath
	}
	return "i:" + n.ID
}

func groupHits(hits []search.Hit) ([]string, map[string]*hitGroup) {
	groups := map[string]*hitGroup{}
	var files []string
	for _, h := range hits {
		if h.Node == nil {
			continue
		}
		k := fileKey(h.Node)
		g := groups[k]
		if g == nil {
			g = &hitGroup{}
			groups[k] = g
			files = append(files, k)
		}
		g.hits = append(g.hits, h)
		if isDocNode(h.Node) {
			g.doc = true
		}
		if isTest(h.Node) {
			g.test = true
		}
	}
	return files, groups
}

func flattenGroups(files []string, groups map[string]*hitGroup) []search.Hit {
	var out []search.Hit
	for _, f := range files {
		g := groups[f]
		if g == nil {
			continue
		}
		out = append(out, g.hits...)
	}
	return out
}

// codeFirst is the code-type prior: code symbols keep their vector order and
// come before documentation and other nodes. Test files/functions are only
// promoted as code when allowTests is true.
func codeFirst(hits []search.Hit, allowTests bool) []search.Hit {
	var code, rest []search.Hit
	for _, h := range hits {
		if isCodeForWhere(h.Node, allowTests) {
			code = append(code, h)
		} else {
			rest = append(rest, h)
		}
	}
	return append(code, rest...)
}

// isCodeForWhere treats code declarations, constants, variables, models,
// services, and non-doc code files as code for vector fusion. Test nodes are
// admitted only when the query asks for tests.
func isCodeForWhere(n *graph.Node, allowTests bool) bool {
	if n == nil || isDocNode(n) {
		return false
	}
	if !allowTests && isTest(n) {
		return false
	}
	if search.CodeNodeTypes[n.Type] {
		return true
	}
	switch n.Type {
	case graph.NodeConstant, graph.NodeVariable, graph.NodeDBModel, graph.NodeService, graph.NodeFile:
		return true
	case graph.NodeTestFile:
		return allowTests
	case graph.NodeDependency:
		return n.Properties != nil && n.Properties["kind"] == "api_call"
	default:
		return false
	}
}

// extendFileTail refills the last whereTailSlots of the top `limit` files
// (or all remaining slots up to `limit` when keyword search is sparse) with
// code symbols from the vector list, code prior already applied.
// Keyword files above that tail stay put. Vector-only code files are used
// only after code files the keyword list already had below the tail.
func extendFileTail(files []string, groups map[string]*hitGroup, vecs []search.Hit, limit int, allowTests bool) []string {
	tail := whereTailSlots
	if limit <= tail {
		return files
	}
	protect := limit - tail
	if protect > len(files) {
		protect = len(files)
	}
	slots := tail
	if avail := limit - protect; avail > slots {
		slots = avail
	}
	protected := map[string]bool{}
	for i := 0; i < protect; i++ {
		protected[files[i]] = true
	}
	inKeyword := map[string]bool{}
	for _, f := range files {
		inKeyword[f] = true
	}
	var picked []string
	seen := map[string]bool{}
	take := func(h search.Hit, fromKeyword bool) {
		if len(picked) >= slots || !isCodeForWhere(h.Node, allowTests) {
			return
		}
		k := fileKey(h.Node)
		if seen[k] || protected[k] {
			return
		}
		if fromKeyword != inKeyword[k] {
			return
		}
		if !inKeyword[k] {
			groups[k] = &hitGroup{hits: []search.Hit{h}, doc: isDocNode(h.Node), test: isTest(h.Node)}
		}
		seen[k] = true
		picked = append(picked, k)
	}
	for _, h := range vecs {
		take(h, true)
	}
	for _, h := range vecs {
		take(h, false)
	}
	if len(picked) == 0 {
		return files
	}
	out := append([]string{}, files[:protect]...)
	out = append(out, picked...)
	for _, f := range files[protect:] {
		if !seen[f] {
			out = append(out, f)
		}
	}
	return out
}

// capMixedTestFiles keeps at most half of the first `limit` files as test files
// when a query asks about both production code and tests, so test files from
// keyword or vector expansion cannot crowd out the code answer.
func capMixedTestFiles(files []string, groups map[string]*hitGroup, limit int) []string {
	if limit < 2 {
		return files
	}
	maxTests := limit / 2
	var window, deferred []string
	tests := 0
	for _, f := range files {
		g := groups[f]
		if g == nil {
			continue
		}
		if len(window) < limit && g.test && tests >= maxTests {
			deferred = append(deferred, f)
			continue
		}
		if len(window) < limit {
			if g.test {
				tests++
			}
			window = append(window, f)
			continue
		}
		deferred = append(deferred, f)
	}
	if len(window) < limit && len(deferred) > 0 {
		need := limit - len(window)
		if need > len(deferred) {
			need = len(deferred)
		}
		window = append(window, deferred[:need]...)
		deferred = deferred[need:]
	}
	return append(window, deferred...)
}

// capDocFiles keeps at most two documentation files inside the first `limit`
// files. Later code files move up into the slots those documents leave.
func capDocFiles(files []string, groups map[string]*hitGroup, limit int) []string {
	var window, deferred []string
	docs := 0
	for _, f := range files {
		g := groups[f]
		if g == nil {
			continue
		}
		if len(window) < limit && g.doc && docs >= 2 {
			deferred = append(deferred, f)
			continue
		}
		if len(window) < limit {
			if g.doc {
				docs++
			}
			window = append(window, f)
			continue
		}
		deferred = append(deferred, f)
	}
	return append(window, deferred...)
}

// rrfFuse is the down-weighted reciprocal rank used when the query names a
// document. Documentation nodes keep a vector share, so a readme can lead.
func rrfFuse(keyword, vectors []search.Hit, weight float64) []search.Hit {
	type cand struct {
		hit     search.Hit
		kw, vec int
	}
	vectorRank := map[string]int{}
	rank := 0
	seenVec := map[string]bool{}
	for _, h := range vectors {
		if h.Node == nil || h.Node.ID == "" || seenVec[h.Node.ID] {
			continue
		}
		seenVec[h.Node.ID] = true
		rank++
		vectorRank[h.Node.ID] = rank
	}
	byID := map[string]*cand{}
	var order []string
	add := func(h search.Hit, kw int) {
		id := h.Node.ID
		c := byID[id]
		if c == nil {
			c = &cand{hit: h}
			byID[id] = c
			order = append(order, id)
		}
		if kw > 0 {
			c.kw = kw
			c.hit = h
		}
		if v := vectorRank[id]; v > 0 {
			c.vec = v
		}
	}
	kwRank := 0
	seenKW := map[string]bool{}
	for _, h := range keyword {
		if h.Node == nil || h.Node.ID == "" || seenKW[h.Node.ID] {
			continue
		}
		seenKW[h.Node.ID] = true
		kwRank++
		add(h, kwRank)
	}
	for _, h := range vectors {
		if h.Node == nil || h.Node.ID == "" || seenKW[h.Node.ID] {
			continue
		}
		seenKW[h.Node.ID] = true
		add(h, 0)
	}
	score := func(c *cand) float64 {
		s := 0.0
		if c.kw > 0 {
			s += 1.0 / float64(whereRRFK+c.kw)
		}
		if c.vec > 0 {
			s += weight / float64(whereRRFK+c.vec)
		}
		return s
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := byID[order[i]], byID[order[j]]
		sa, sb := score(a), score(b)
		if sa != sb {
			return sa > sb
		}
		ak, bk := a.kw, b.kw
		if ak == 0 {
			ak = 1 << 20
		}
		if bk == 0 {
			bk = 1 << 20
		}
		if ak != bk {
			return ak < bk
		}
		return order[i] < order[j]
	})
	out := make([]search.Hit, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id].hit)
	}
	return out
}

func queryNamesDoc(query string) bool {
	for _, w := range strings.Fields(strings.ToLower(query)) {
		w = strings.Trim(w, "`.,:;?!\"'()[]{}")
		switch w {
		case "doc", "docs", "readme", "documentation", "markdown", "guide", "adr":
			return true
		}
	}
	return false
}

func isDocNode(n *graph.Node) bool {
	if n == nil {
		return false
	}
	if search.DocNodeTypes[n.Type] {
		return true
	}
	switch strings.ToLower(filepath.Ext(n.FilePath)) {
	case ".md", ".mdx", ".rst", ".adoc":
		return true
	}
	return false
}

func firstDocLine(doc string) string {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return ""
	}
	if i := strings.IndexAny(doc, "\r\n"); i >= 0 {
		doc = doc[:i]
	}
	return strings.Join(strings.Fields(doc), " ")
}

func renderWhere(w io.Writer, payload json.RawMessage, asJSON bool) error {
	if asJSON {
		var value any
		if err := json.Unmarshal(payload, &value); err != nil {
			return err
		}
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		return enc.Encode(value)
	}
	var result WhereResult
	if err := json.Unmarshal(payload, &result); err != nil {
		return err
	}
	if len(result.Hits) == 0 {
		_, err := fmt.Fprintln(w, "No results found.")
		return err
	}
	for _, h := range result.Hits {
		line := fmt.Sprintf("%s:%d %s %s", h.FilePath, h.Line, h.Type, h.Name)
		if h.Doc != "" {
			line += ", " + h.Doc
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}
