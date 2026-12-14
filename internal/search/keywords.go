package search

import (
	"context"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Ranking for where and rag, applied on top of the kit's weighted share.
// A query with no identifier and no synonym is left untouched, so pinned
// scores and rag's result list stay put. Anything else is reordered with
// identifier pins, BM25 over name, path, doc, signature and call names,
// reciprocal-rank fusion against today's score, a directory prior, and at
// most two hits from one file. Stems and synonyms feed BM25 only. The +1
// pin is an exact identifier from the query, never a stem or a synonym.

const (
	bm25K1 = 1.2
	bm25B  = 0.75
	// rrfK is the reciprocal-rank constant. Rank 1 on one list is 1/61.
	rrfK = 60
)

// synonymGroups are the code words that should find each other. Short,
// ubiquitous members (new, add, init, auth) are not used to pull extra
// nodes; they still match a node that is already a candidate.
var synonymGroups = layers.SearchSynonymGroups

var hyphenated = regexp.MustCompile(`([A-Za-z])-([A-Za-z])`)

func canonSynonym(term string) string {
	return layers.SearchSynonym(term)
}

// retrievalSynonym is a group member long enough to search for on its own.
// "new" and "add" would admit every constructor.
func retrievalSynonym(term string) bool {
	return len(term) >= 5 && term != "new" && term != "add"
}

func lightStem(w string) string {
	return layers.SearchStem(w)
}

func canonStemSynonym(stem string) string {
	return layers.SearchStemSynonym(stem)
}

func tokensMatch(term, token string) bool {
	if term == token {
		return true
	}
	st, sk := lightStem(term), lightStem(token)
	if st == sk {
		return true
	}
	// Silent-e normalization: "changing"->"chang" matches "change"->"change",
	// "handling"->"handl" matches "handle"->"handle", "ignoring"->"ignor" matches "ignore".
	if len(st) >= 4 && len(sk) >= 4 && (st+"e" == sk || sk+"e" == st) {
		return true
	}
	ct, ck := canonSynonym(term), canonSynonym(token)
	if ct != "" && ct == ck {
		return true
	}
	cs1, cs2 := canonStemSynonym(st), canonStemSynonym(sk)
	return cs1 != "" && cs1 == cs2
}

func countMatches(tokens []string, term string) float64 {
	n := 0.0
	st := lightStem(term)
	for _, tok := range tokens {
		if tokensMatch(term, tok) {
			n += 1.0
		} else if len(st) >= 5 && strings.HasPrefix(tok, st) {
			n += PrefixCredit
		} else if len(tok) >= 5 && strings.HasPrefix(st, tok) {
			n += PrefixCredit * 0.8
		}
	}
	return n
}

// extraTerms are synonym-table spellings of the query that KeywordSearch
// would otherwise miss, such as reindex for rebuilt. Hyphens are joined
// first so re-index is one word. Light stems are not search terms: "embed"
// and "change" would admit every symbol that contains them. Stemming still
// counts inside BM25, through tokensMatch.
func extraTerms(query string) []string {
	base := QueryTerms(query)
	joined := QueryTerms(hyphenated.ReplaceAllString(query, "$1$2"))
	seen := map[string]bool{}
	for _, t := range base {
		seen[t] = true
	}
	var out []string
	add := func(s string) {
		if s == "" || seen[s] || !retrievalSynonym(s) {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	consider := func(t string) {
		if c := canonSynonym(t); c != "" {
			for _, g := range synonymGroups {
				if g[0] != c {
					continue
				}
				for _, w := range g {
					add(w)
				}
			}
		}
	}
	for _, t := range append(append([]string{}, base...), joined...) {
		consider(t)
	}
	return out
}

// identifiers are CamelCase, snake_case, or dotted tokens (backticked or plain).
// Single lowercase or capitalised words (e.g. `sync`, `worker`, `Format`) are
// left to BM25 so CLI subcommands and common method names do not pin unrelated
// helpers or test fixtures.
func identifiers(query string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.Trim(s, "`")
		if len(s) < 3 || seen[s] || strings.ContainsAny(s, " \t\n") {
			return
		}
		if !identifierShaped(s) {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for i := 0; i < len(query); i++ {
		if query[i] != '`' {
			continue
		}
		j := strings.IndexByte(query[i+1:], '`')
		if j < 0 {
			break
		}
		add(query[i+1 : i+1+j])
		i += j + 1
	}
	var cur []rune
	flush := func() {
		if len(cur) == 0 {
			return
		}
		s := string(cur)
		// Dotted names were split on '.'; rejoin a trailing dotted run below.
		add(s)
		cur = cur[:0]
	}
	runes := []rune(query)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == '`' {
			flush()
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' {
			cur = append(cur, r)
			continue
		}
		flush()
	}
	flush()
	return out
}

func identifierShaped(s string) bool {
	if strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.Contains(s, "..") {
		return false
	}
	// "cache.md" is a file name. "search.Hybrid" is a dotted symbol.
	if i := strings.LastIndex(s, "."); i >= 0 && fileExtension(s[i+1:]) {
		return false
	}
	if strings.Contains(s, "_") || strings.Contains(s, ".") {
		return strings.IndexFunc(s, unicode.IsLetter) >= 0
	}
	var prev rune
	transitions := 0
	for i, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
		if i > 0 && unicode.IsUpper(r) && !unicode.IsUpper(prev) {
			transitions++
		}
		// HTTPClient: a lower letter after an upper run, past the first rune.
		if i > 1 && unicode.IsLower(r) && unicode.IsUpper(prev) {
			transitions++
		}
		prev = r
	}
	return transitions > 0
}

// canonicalIdent normalizes snake_case, camelCase, PascalCase and kebab-case
// identifiers to a lowercase separator-free form (e.g. "auto_summarize" and
// "AutoSummarize" both yield "autosummarize").
func canonicalIdent(s string) string {
	toks := Tokenize(s)
	if len(toks) == 0 {
		return ""
	}
	return strings.Join(toks, "")
}

// identStyleVariants returns alternate casing forms (PascalCase, camelCase,
// snake_case) for multi-token identifiers so cross-language queries can match
// snake_case <-> CamelCase symbols via indexed lookups.
func identStyleVariants(name string) []string {
	toks := Tokenize(name)
	if len(toks) < 2 {
		return nil
	}
	var pascal, camel strings.Builder
	for i, tok := range toks {
		if tok == "" {
			continue
		}
		runes := []rune(tok)
		upper := string(unicode.ToUpper(runes[0])) + string(runes[1:])
		pascal.WriteString(upper)
		if i == 0 {
			camel.WriteString(tok)
		} else {
			camel.WriteString(upper)
		}
	}
	snake := strings.Join(toks, "_")
	seen := map[string]bool{name: true}
	var out []string
	for _, v := range []string{pascal.String(), camel.String(), snake} {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func fileExtension(ext string) bool {
	switch strings.ToLower(ext) {
	case "go", "md", "py", "txt", "json", "yml", "yaml", "js", "ts", "tsx", "html", "css", "sh", "tf", "mod", "sum", "xml", "toml":
		return true
	default:
		return false
	}
}

func refineHybrid(ctx context.Context, store graph.Store, query string, res *HybridResult, opts HybridOptions) *HybridResult {
	if res == nil {
		return nil
	}
	idents := identifiers(query)
	extras := extraTerms(query)
	terms := QueryTerms(hyphenated.ReplaceAllString(query, "$1$2"))
	// Where opts in through the context. A kit field would need a new pkg/kit
	// pin before the application could build outside the workspace. Rag leaves
	// the context unset, so its order stays on the weighted shares.
	if whereQuery(ctx) {
		if ranked := rankWhere(ctx, store, query, res, opts, idents, extras, terms); ranked != nil {
			return ranked
		}
	}
	// Directory overlap alone must not re-rank. A path query such as
	// kitgolden/docs/adr-001-cache.md shares directory tokens with every hit
	// and would reshuffle rag and brief, whose goldens pin today's order.
	if len(idents) == 0 && len(extras) == 0 {
		return res
	}

	hits := append([]Hit(nil), res.Results...)
	shares := map[string]float64{}
	// The synonym or the identifier can name a node the first pass never saw.
	terms = append(terms, extras...)
	if len(terms) > 0 {
		kw := KeywordSearch(ctx, store, strings.Join(terms, " "))
		hits, shares = InjectKeywordResults(hits, kw, opts.Types, opts.NoDocs, opts.Package, opts.Language)
	}
	if opts.Keep != nil {
		hits = filterKept(hits, opts.Keep)
	}
	oldScore := map[string]float64{}
	for _, h := range res.Results {
		if h.Node != nil {
			oldScore[h.Node.ID] = h.Score
		}
	}

	pins := map[string]bool{}
	normPins := map[string]bool{}
	for _, id := range idents {
		for _, n := range lookupExact(ctx, store, id) {
			if n == nil || !acceptNode(n, opts) {
				continue
			}
			hits = addHit(hits, Hit{Node: n})
			pins[n.ID] = true
		}
		for _, n := range lookupNormalized(ctx, store, id) {
			if n == nil || pins[n.ID] || !acceptNode(n, opts) {
				continue
			}
			hits = addHit(hits, Hit{Node: n})
			normPins[n.ID] = true
		}
	}

	hits = scoreHits(hits, terms, shares, oldScore, pins, normPins)
	hits = collapseAndDiversify(hits)
	if opts.MinScore > 0 {
		kept := hits[:0]
		for _, h := range hits {
			if h.Score >= opts.MinScore {
				kept = append(kept, h)
			}
		}
		hits = kept
	}
	// Ranked counted the kit's list before its limit. Diversity can drop
	// some of that page; synonym and identifier hits can add to it.
	ranked := res.Ranked
	keptID := map[string]bool{}
	for _, h := range hits {
		if h.Node != nil {
			keptID[h.Node.ID] = true
		}
	}
	for _, h := range res.Results {
		if h.Node != nil && !keptID[h.Node.ID] {
			ranked--
		}
	}
	if len(hits) > ranked {
		ranked = len(hits)
	}
	if ranked < 0 {
		ranked = len(hits)
	}
	res.Ranked = ranked
	limit := opts.Limit
	if limit <= 0 {
		limit = 15
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	res.Results = hits
	return res
}

func filterKept(hits []Hit, keep func(*graph.Node) bool) []Hit {
	out := hits[:0]
	for _, h := range hits {
		if h.Node != nil && keep(h.Node) {
			out = append(out, h)
		}
	}
	return out
}

func acceptNode(n *graph.Node, opts HybridOptions) bool {
	if opts.NoDocs && DocNodeTypes[n.Type] {
		return false
	}
	if len(opts.Types) > 0 && !opts.Types[n.Type] {
		return false
	}
	if opts.Package != "" && !strings.Contains(strings.ToLower(n.Package), strings.ToLower(opts.Package)) {
		return false
	}
	if opts.Language != "" && !strings.EqualFold(n.Language, opts.Language) {
		return false
	}
	return opts.Keep == nil || opts.Keep(n)
}

func addHit(hits []Hit, h Hit) []Hit {
	if h.Node == nil {
		return hits
	}
	for _, old := range hits {
		if old.Node != nil && old.Node.ID == h.Node.ID {
			return hits
		}
	}
	return append(hits, h)
}

func lookupExact(ctx context.Context, store graph.Store, ident string) []*graph.Node {
	var out []*graph.Node
	if nodes, err := store.QueryNodes(ctx, graph.NodeFilter{NamePattern: ident}); err == nil {
		out = append(out, nodes...)
	}
	if i := strings.LastIndex(ident, "."); i >= 0 {
		last := ident[i+1:]
		if last != ident {
			if nodes, err := store.QueryNodes(ctx, graph.NodeFilter{NamePattern: last}); err == nil {
				for _, n := range nodes {
					if n != nil && (n.Name == last || n.QualifiedName == ident) {
						out = append(out, n)
					}
				}
			}
		}
	}
	return out
}

func lookupNormalized(ctx context.Context, store graph.Store, ident string) []*graph.Node {
	base := ident
	if i := strings.LastIndex(ident, "."); i >= 0 && i < len(ident)-1 {
		base = ident[i+1:]
	}
	variants := identStyleVariants(base)
	if len(variants) == 0 {
		return nil
	}
	var out []*graph.Node
	seen := map[string]bool{}
	if idx, ok := store.(whereNames); ok {
		for _, v := range variants {
			syms, err := idx.SymbolsNamed(ctx, v)
			if err != nil {
				continue
			}
			for _, e := range syms {
				if e.NodeID == "" || seen[e.NodeID] {
					continue
				}
				n, err := store.GetNode(ctx, e.NodeID)
				if err != nil || n == nil || n.ID == "" {
					continue
				}
				seen[n.ID] = true
				out = append(out, n)
			}
		}
		return out
	}
	for _, v := range variants {
		nodes, err := store.QueryNodes(ctx, graph.NodeFilter{NamePattern: v})
		if err != nil {
			continue
		}
		for _, n := range nodes {
			if n == nil || n.ID == "" || seen[n.ID] {
				continue
			}
			seen[n.ID] = true
			out = append(out, n)
		}
	}
	return out
}

func scoreHits(hits []Hit, terms []string, shares, oldScore map[string]float64, pins, normPins map[string]bool) []Hit {
	bm := bm25Scores(hits, terms)
	path := make([]float64, len(hits))
	var maxBM, maxPath float64
	for i, h := range hits {
		if h.Node == nil {
			continue
		}
		if bm[h.Node.ID] > maxBM {
			maxBM = bm[h.Node.ID]
		}
		path[i] = directoryPrior(h.Node, terms)
		if path[i] > maxPath {
			maxPath = path[i]
		}
	}
	// Rank lists for reciprocal-rank fusion: today's score, BM25, path prior.
	order := make([]int, len(hits))
	for i := range order {
		order[i] = i
	}
	rrf := map[int]float64{}
	fuse := func(less func(i, j int) bool) {
		sort.SliceStable(order, less)
		rank := 0
		for _, i := range order {
			if hits[i].Node == nil {
				continue
			}
			rank++
			rrf[i] += 1.0 / float64(rrfK+rank)
		}
	}
	fuse(func(a, b int) bool {
		return blendedOld(hits[a], shares, oldScore) > blendedOld(hits[b], shares, oldScore)
	})
	fuse(func(a, b int) bool { return bmOf(hits[a], bm) > bmOf(hits[b], bm) })
	if maxPath > 0 {
		fuse(func(a, b int) bool { return path[a] > path[b] })
	}
	var maxRRF float64
	for _, v := range rrf {
		if v > maxRRF {
			maxRRF = v
		}
	}

	for i, h := range hits {
		if h.Node == nil {
			continue
		}
		old := blendedOld(h, shares, oldScore)
		bmN := 0.0
		if maxBM > 0 {
			bmN = bm[h.Node.ID] / maxBM
		}
		pathN := 0.0
		if maxPath > 0 {
			pathN = path[i] / maxPath
		}
		rrfN := 0.0
		if maxRRF > 0 {
			rrfN = rrf[i] / maxRRF
		}
		// BM25 carries the synonym and stem evidence. The kit's score stays in
		// the blend so a strong vector hit is not discarded, and it is no
		// longer large enough to hide a name that actually says the query.
		// Exact pins (+1.5) strictly outrank normalized matches (+0.4) because
		// base score is in [0, 1].
		score := 0.20*old + 0.50*bmN + 0.15*pathN + 0.15*rrfN
		if pins[h.Node.ID] {
			score += 1.5
		} else if normPins[h.Node.ID] {
			score += 0.4
		}
		hits[i].Score = score
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		idi, idj := "", ""
		if hits[i].Node != nil {
			idi = hits[i].Node.ID
		}
		if hits[j].Node != nil {
			idj = hits[j].Node.ID
		}
		return idi < idj
	})
	return hits
}

func blendedOld(h Hit, shares, oldScore map[string]float64) float64 {
	if h.Node == nil {
		return 0
	}
	if s, ok := oldScore[h.Node.ID]; ok && s > 0 {
		return s
	}
	share := shares[h.Node.ID]
	score := 0.55*(share*0.5) + 0.20*share
	if CodeNodeTypes[h.Node.Type] {
		score += 0.10
	}
	return score
}

func bmOf(h Hit, bm map[string]float64) float64 {
	if h.Node == nil {
		return 0
	}
	return bm[h.Node.ID]
}

func directoryPrior(n *graph.Node, terms []string) float64 {
	if n == nil || n.FilePath == "" {
		return 0
	}
	dir := filepath.ToSlash(filepath.Dir(n.FilePath))
	if dir == "." || dir == "" {
		return 0
	}
	var toks []string
	for _, seg := range strings.Split(dir, "/") {
		toks = append(toks, Tokenize(seg)...)
	}
	if len(toks) == 0 {
		return 0
	}
	s := 0.0
	for _, term := range terms {
		if TermCredit(term, toks) > 0 || countMatches(toks, term) > 0 {
			s++
		}
	}
	return s
}

func bm25Scores(hits []Hit, terms []string) map[string]float64 {
	return bm25ScoresCached(hits, terms, newQueryCredits(terms))
}

// Query expansion is immutable. Repeated document tokens reuse numeric
// credits, including across graph-expansion rescoring in the same request.
type queryTerm struct{ word, stem, syn, stemSyn string }
type queryCredits struct {
	terms  []queryTerm
	tokens map[string][]float64
}

func newQueryCredits(terms []string) *queryCredits {
	c := &queryCredits{tokens: map[string][]float64{}}
	for _, term := range terms {
		stem := lightStem(term)
		c.terms = append(c.terms, queryTerm{term, stem, canonSynonym(term), canonStemSynonym(stem)})
	}
	return c
}
func (c *queryCredits) credits(token string) []float64 {
	if got, ok := c.tokens[token]; ok {
		return got
	}
	stem := lightStem(token)
	syn, stemSyn := canonSynonym(token), canonStemSynonym(stem)
	got := make([]float64, len(c.terms))
	for i, t := range c.terms {
		match := t.word == token || t.stem == stem || (len(t.stem) >= 4 && len(stem) >= 4 && (t.stem+"e" == stem || stem+"e" == t.stem)) || (t.syn != "" && t.syn == syn) || (t.stemSyn != "" && t.stemSyn == stemSyn)
		switch {
		case match:
			got[i] = 1
		case len(t.stem) >= 5 && strings.HasPrefix(token, t.stem):
			got[i] = PrefixCredit
		case len(token) >= 5 && strings.HasPrefix(t.stem, token):
			got[i] = PrefixCredit * .8
		}
	}
	c.tokens[token] = got
	return got
}
func (c *queryCredits) counts(tokens []string) []float64 {
	out := make([]float64, len(c.terms))
	for _, token := range tokens {
		for i, credit := range c.credits(token) {
			out[i] += credit
		}
	}
	return out
}
func bm25ScoresCached(hits []Hit, terms []string, credits *queryCredits) map[string]float64 {
	out := map[string]float64{}
	if len(terms) == 0 || len(hits) == 0 {
		return out
	}
	docLengths := make([]float64, len(hits))
	weights := make([][]float64, len(hits))
	var sumDL float64
	nDoc := 0
	for i, h := range hits {
		if h.Node == nil {
			continue
		}
		f := nodeFields(h.Node)
		docLengths[i] = f.dl
		name, qual, doc, calls := credits.counts(f.name), credits.counts(f.qual), credits.counts(f.doc), credits.counts(f.calls)
		weights[i] = make([]float64, len(terms))
		for j := range terms {
			weights[i][j] = 3*name[j] + 2*qual[j] + doc[j] + .5*calls[j]
		}
		sumDL += f.dl
		nDoc++
	}
	if nDoc == 0 {
		return out
	}
	avg := sumDL / float64(nDoc)
	if avg == 0 {
		avg = 1
	}
	for termIndex := range terms {
		df := 0
		tf := make([]float64, len(hits))
		for i, h := range hits {
			if h.Node == nil {
				continue
			}
			w := weights[i][termIndex]
			tf[i] = w
			if w > 0 {
				df++
			}
		}
		if df == 0 {
			continue
		}
		idf := math.Log(1 + (float64(nDoc)-float64(df)+0.5)/(float64(df)+0.5))
		for i, h := range hits {
			if h.Node == nil || tf[i] == 0 {
				continue
			}
			norm := 1 - bm25B + bm25B*docLengths[i]/avg
			sat := (tf[i] * (bm25K1 + 1)) / (tf[i] + bm25K1*norm)
			out[h.Node.ID] += idf * sat
		}
	}
	return out
}

func nodeFields(n *graph.Node) (f struct {
	name, qual, doc, calls []string
	dl                     float64
}) {
	f.name = Tokenize(n.Name)
	f.qual = append(Tokenize(n.QualifiedName), Tokenize(n.Package)...)
	if n.FilePath != "" {
		for _, seg := range strings.Split(filepath.ToSlash(n.FilePath), "/") {
			f.qual = append(f.qual, Tokenize(seg)...)
		}
	}
	f.doc = Tokenize(strings.TrimSpace(n.DocComment + " " + n.Signature))
	if n.Properties != nil {
		for _, key := range []string{"path", "full_path", "http_method", "handler", "prefix", graph.PropArchRole} {
			if v := n.Properties[key]; v != "" {
				f.doc = append(f.doc, Tokenize(v)...)
			}
		}
		for _, key := range []string{"unresolved_calls", "fields", "methods", "implements", "bases", "receiver", "class"} {
			if v := n.Properties[key]; v != "" {
				f.calls = append(f.calls, Tokenize(v)...)
			}
		}
	}
	callsDL := len(f.calls)
	if callsDL > 20 {
		callsDL = 20
	}
	f.dl = float64(len(f.name) + len(f.qual) + len(f.doc) + callsDL)
	return f
}

func collapseAndDiversify(hits []Hit) []Hit {
	nodes := make([]*graph.Node, 0, len(hits))
	for _, h := range hits {
		nodes = append(nodes, h.Node)
	}
	hits = canonicalHits(hits, packageOwners(nodes))
	perFile := map[string]int{}
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if h.Node == nil {
			continue
		}
		if fp := h.Node.FilePath; fp != "" {
			if perFile[fp] >= 2 {
				continue
			}
			perFile[fp]++
		}
		out = append(out, h)
	}
	return out
}

// whereNames is the parser evidence a linked graph keeps: symbol names and
// the call sites that mention them. A store without it still ranks on text.
type whereNames interface {
	ReferencesTo(context.Context, string) ([]embedded.FileIndexEntry, error)
	SymbolsNamed(context.Context, string) ([]embedded.FileIndexEntry, error)
}

type identQ struct {
	full, name, qual string
	canon            string
	multi            bool
}

// forEachToken invokes fn for each lower-cased identifier/word token in s,
// matching Tokenize's splitting rules without allocating a token slice.
func forEachToken(s string, fn func(string)) {
	layers.EachSearchToken(s, fn)
}

type termMatcher struct {
	nTerms      int
	exact       map[string][]int
	stem        map[string][]int
	syn         map[string][]int
	prefixTerms []struct {
		prefix string
		idx    int
	}
}

func newTermMatcher(terms []string) *termMatcher {
	m := &termMatcher{
		nTerms: len(terms),
		exact:  make(map[string][]int, len(terms)),
		stem:   make(map[string][]int, len(terms)*2),
		syn:    make(map[string][]int, len(terms)),
	}
	addIdx := func(mp map[string][]int, k string, idx int) {
		if k == "" {
			return
		}
		for _, old := range mp[k] {
			if old == idx {
				return
			}
		}
		mp[k] = append(mp[k], idx)
	}
	for i, t := range terms {
		addIdx(m.exact, t, i)
		st := lightStem(t)
		addIdx(m.stem, st, i)
		// Silent-e pairing: "change" -> also index "chang" so "changing" matches.
		if len(st) >= 5 && strings.HasSuffix(st, "e") {
			addIdx(m.stem, st[:len(st)-1], i)
		}
		if len(st) >= 4 {
			addIdx(m.stem, st+"e", i)
		}
		if cs := canonSynonym(t); cs != "" {
			addIdx(m.syn, cs, i)
		}
		if cs := canonStemSynonym(st); cs != "" {
			addIdx(m.syn, cs, i)
		}
		if len(st) >= 5 {
			m.prefixTerms = append(m.prefixTerms, struct {
				prefix string
				idx    int
			}{st, i})
		}
	}
	return m
}

func (m *termMatcher) matchToken(tok string, hit func(idx int)) {
	for _, idx := range m.exact[tok] {
		hit(idx)
	}
	st := lightStem(tok)
	for _, idx := range m.stem[st] {
		hit(idx)
	}
	if cs := canonSynonym(tok); cs != "" {
		for _, idx := range m.syn[cs] {
			hit(idx)
		}
	}
	if cs := canonStemSynonym(st); cs != "" {
		for _, idx := range m.syn[cs] {
			hit(idx)
		}
	}
	if len(tok) >= 5 {
		for _, p := range m.prefixTerms {
			if strings.HasPrefix(tok, p.prefix) || strings.HasPrefix(p.prefix, tok) {
				hit(p.idx)
			}
		}
	}
}

// rankWhere scores a where question over the graph, not only the names the
// kit already matched. Nil means the caller should keep the ordinary ranking.
func rankWhere(ctx context.Context, store graph.Store, query string, res *HybridResult, opts HybridOptions, idents, extras, terms []string) *HybridResult {
	if ctx.Value(whereAggregateKey{}) == nil && opts.Keep == nil && opts.Package == "" {
		if provider, ok := store.(aggregateStore); ok {
			var ranked *HybridResult
			supported, err := provider.WithSearchAggregate(ctx, func(a *embedded.SearchAggregate) error {
				for _, term := range append(append([]string{}, terms...), extras...) {
					if len(term) >= 256 {
						return errAggregateFallback
					}
				}
				for _, hit := range res.Results {
					if hit.Node != nil {
						id, err := a.Ordinal(hit.Node.ID)
						if err != nil {
							return err
						}
						if id == 0 {
							return errAggregateFallback
						}
					}
				}
				ranked = rankWhere(context.WithValue(a.Context(), whereAggregateKey{}, a), store, query, res, opts, idents, extras, terms)
				return nil
			})
			if supported && err == nil {
				return ranked
			}
		}
	}
	bmTerms := terms
	if len(bmTerms) == 0 {
		bmTerms = append([]string{}, extras...)
	}
	acquisitionTerms := bmTerms
	aggregate, _ := ctx.Value(whereAggregateKey{}).(*embedded.SearchAggregate)
	if aggregate != nil {
		acquisitionTerms = nil
	}
	nodes, corpusSize, indexed, err := whereCandidateNodes(ctx, store, acquisitionTerms, idents)
	if err != nil || corpusSize == 0 {
		return nil
	}
	byID := make(map[string]*graph.Node, len(nodes))
	externalIDs := map[string]bool{}
	fileNodeByPath := make(map[string]*graph.Node)
	for _, n := range nodes {
		if n != nil && n.ID != "" {
			byID[n.ID] = n
			if n.Type == graph.NodeFile && n.FilePath != "" {
				fileNodeByPath[n.FilePath] = n
			}
		}
	}
	for _, h := range res.Results {
		if h.Node != nil && h.Node.ID != "" && byID[h.Node.ID] == nil {
			n := h.Node
			if indexed {
				if stored, e := store.GetNode(ctx, n.ID); e == nil && stored != nil {
					n = stored
				} else {
					corpusSize++
					externalIDs[n.ID] = true
				}
			} else {
				corpusSize++
			}
			byID[n.ID] = n
			nodes = append(nodes, n)
			if n.Type == graph.NodeFile && n.FilePath != "" {
				fileNodeByPath[n.FilePath] = n
			}
		}
	}
	fetched := 0
	const maxFetchedNodes = 120
	ensure := func(id string) *graph.Node {
		if id == "" {
			return nil
		}
		if n := byID[id]; n != nil {
			return n
		}
		if !indexed && fetched >= maxFetchedNodes {
			return nil
		}
		if !indexed {
			fetched++
		}
		n, err := store.GetNode(ctx, id)
		if err != nil || n == nil || n.ID == "" {
			return nil
		}
		byID[n.ID] = n
		nodes = append(nodes, n)
		if !indexed {
			corpusSize++
		}
		return n
	}

	asksCalls, asksTests, skipsTests, asksImpl, asksFlow := whereIntent(query)
	allowTestExpand := asksTests && !skipsTests
	// A test that calls the named identifier is a caller: "callers of X"
	// counts it even though the question does not ask for tests.
	allowTestCallers := allowTestExpand || (asksCalls && !skipsTests)
	mixedCodeTests := allowTestExpand && QueryAsksCodeWithTests(query)
	ids := parseIdents(idents)
	defs := map[string]bool{}
	normDefs := map[string]bool{}
	callers := map[string]bool{}
	normCallers := map[string]bool{}
	mention := map[string]int{}
	noteFile := func(path string) {
		if path != "" {
			mention[path]++
		}
	}
	for _, n := range nodes {
		if !whereAcceptForIntent(n, opts, allowTestExpand) {
			continue
		}
		for _, iq := range ids {
			if nodeNamesIdent(n, iq) && nodeQualOK(n, iq) {
				defs[n.ID] = true
			} else if iq.multi && nodeMatchesCanonIdent(n, iq) && nodeQualOK(n, iq) {
				normDefs[n.ID] = true
			}
			if n.Properties != nil && iq.name != "" && listHas(n.Properties["unresolved_calls"], iq.name) && nodeQualOK(n, iq) {
				if !isTestNode(n) || allowTestCallers {
					callers[n.ID] = true
					noteFile(n.FilePath)
				}
			}
		}
	}
	if idx, ok := store.(whereNames); ok {
		identLimit := len(ids)
		if identLimit > 10 {
			identLimit = 10
		}
		for _, iq := range ids[:identLimit] {
			seenKey := map[string]bool{}
			for _, key := range []string{iq.name, iq.full} {
				if key == "" || seenKey[key] {
					continue
				}
				seenKey[key] = true
				refs, err := idx.ReferencesTo(ctx, key)
				if err == nil {
					refCap := len(refs)
					if refCap > 200 {
						refCap = 200
					}
					for _, e := range refs[:refCap] {
						if !refKindUseful(e.Kind) || !refMatches(e, iq) {
							continue
						}
						if !allowTestCallers && isTestPath(e.FilePath) {
							continue
						}
						if n := ensure(e.NodeID); n != nil && whereAcceptForIntent(n, opts, allowTestCallers) {
							if !isTestNode(n) || allowTestCallers {
								callers[n.ID] = true
								noteFile(n.FilePath)
							}
						}
						if !isTestPath(e.FilePath) || allowTestCallers {
							noteFile(e.FilePath)
						}
					}
				}
				syms, err := idx.SymbolsNamed(ctx, key)
				if err == nil {
					for _, e := range syms {
						n := ensure(e.NodeID)
						if n == nil || !whereAcceptForIntent(n, opts, allowTestExpand) || !nodeNamesIdent(n, iq) {
							continue
						}
						if iq.qual != "" && !refMatches(e, iq) && !nodeQualOK(n, iq) {
							continue
						}
						defs[n.ID] = true
						noteFile(n.FilePath)
					}
				}
			}
			// Cross-style snake_case <-> CamelCase index lookups feed normDefs/normCallers
			// only; they never earn the exact-pin bonus.
			if iq.multi {
				for _, variant := range identStyleVariants(iq.name) {
					if seenKey[variant] {
						continue
					}
					seenKey[variant] = true
					vq := identQ{full: variant, name: variant, qual: iq.qual, canon: iq.canon, multi: true}
					if syms, err := idx.SymbolsNamed(ctx, variant); err == nil {
						for _, e := range syms {
							n := ensure(e.NodeID)
							if n == nil || defs[n.ID] || !whereAcceptForIntent(n, opts, allowTestExpand) {
								continue
							}
							if iq.qual != "" && !refMatches(e, vq) && !nodeQualOK(n, iq) {
								continue
							}
							normDefs[n.ID] = true
							noteFile(n.FilePath)
						}
					}
					if refs, err := idx.ReferencesTo(ctx, variant); err == nil {
						refCap := len(refs)
						if refCap > 100 {
							refCap = 100
						}
						for _, e := range refs[:refCap] {
							if !refKindUseful(e.Kind) {
								continue
							}
							if !allowTestExpand && isTestPath(e.FilePath) {
								continue
							}
							if n := ensure(e.NodeID); n != nil && !callers[n.ID] && whereAcceptForIntent(n, opts, allowTestExpand) {
								if !isTestNode(n) || allowTestExpand {
									normCallers[n.ID] = true
									noteFile(n.FilePath)
								}
							}
							if !isTestPath(e.FilePath) || allowTestExpand {
								noteFile(e.FilePath)
							}
						}
					}
				}
			}
		}
	}
	for id := range defs {
		delete(normDefs, id)
	}
	for id := range callers {
		delete(normCallers, id)
	}
	var aggregateDF []int
	if aggregate != nil {
		pins := map[string]bool{}
		for _, set := range []map[string]bool{defs, normDefs, callers, normCallers} {
			for id := range set {
				pins[id] = true
			}
		}
		selected, df, err := selectWhereAggregate(aggregate, bmTerms, opts, allowTestExpand, corpusSize, pins)
		if err != nil {
			return nil
		}
		aggregateDF = df
		nodes = selected
		for _, n := range nodes {
			byID[n.ID] = n
			if n.Type == graph.NodeFile && n.FilePath != "" {
				fileNodeByPath[n.FilePath] = n
			}
		}
	}

	if indexed {
		orderWhereCandidates(store, nodes, externalIDs)
	}
	matcher := newTermMatcher(bmTerms)
	useMask := len(bmTerms) <= 64

	df := make([]int, len(bmTerms))
	if aggregateDF != nil {
		copy(df, aggregateDF)
	}
	type matchedNode struct {
		n        *graph.Node
		hits     int
		rare     bool
		coreMask uint64
		coreList []int
	}
	var matched []matchedNode
	var allSeen, coreSeen []bool
	if !useMask {
		allSeen = make([]bool, len(bmTerms))
		coreSeen = make([]bool, len(bmTerms))
	}
	for _, n := range nodes {
		if !whereAcceptForIntent(n, opts, allowTestExpand) {
			continue
		}
		var allMask, coreMask uint64
		var coreList []int
		hitsN := 0
		if !useMask {
			clear(allSeen)
			clear(coreSeen)
		}
		mark := func(idx int, core bool) {
			if useMask {
				bit := uint64(1) << uint(idx)
				if allMask&bit == 0 {
					allMask |= bit
					hitsN++
					if aggregateDF == nil {
						df[idx]++
					}
				}
				if core {
					coreMask |= bit
				}
			} else {
				if !allSeen[idx] {
					allSeen[idx] = true
					hitsN++
					if aggregateDF == nil {
						df[idx]++
					}
				}
				if core && !coreSeen[idx] {
					coreSeen[idx] = true
					coreList = append(coreList, idx)
				}
			}
		}
		scanField := func(s string, core bool) {
			if s == "" {
				return
			}
			forEachToken(s, func(tok string) {
				matcher.matchToken(tok, func(idx int) {
					mark(idx, core)
				})
			})
		}
		layers.EachSearchField(n, scanField)
		pinned := defs[n.ID] || normDefs[n.ID] || callers[n.ID] || normCallers[n.ID]
		if hitsN > 0 || pinned {
			matched = append(matched, matchedNode{
				n:        n,
				hits:     hitsN,
				rare:     pinned,
				coreMask: coreMask,
				coreList: coreList,
			})
		}
	}
	if len(matched) == 0 {
		return nil
	}
	rareCut := corpusSize / 8
	if rareCut < 40 {
		rareCut = 40
	}
	var rareMask uint64
	if useMask {
		for idx, c := range df {
			if c > 0 && c <= rareCut {
				rareMask |= uint64(1) << uint(idx)
			}
		}
	}
	for i := range matched {
		if matched[i].rare || matched[i].hits >= 2 {
			continue
		}
		if useMask {
			if matched[i].coreMask&rareMask != 0 {
				matched[i].rare = true
			}
		} else {
			for _, idx := range matched[i].coreList {
				if df[idx] > 0 && df[idx] <= rareCut {
					matched[i].rare = true
					break
				}
			}
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].rare != matched[j].rare {
			return matched[i].rare
		}
		return matched[i].hits > matched[j].hits
	})
	const candidateCap = 2500
	hits := make([]Hit, 0, min(len(matched), candidateCap))
	inHits := make(map[string]bool, min(len(matched), candidateCap))
	for _, m := range matched {
		pinned := defs[m.n.ID] || normDefs[m.n.ID] || callers[m.n.ID] || normCallers[m.n.ID]
		if !m.rare && m.hits < 2 && !pinned {
			continue
		}
		if len(hits) >= candidateCap && !pinned {
			continue
		}
		hits = append(hits, Hit{Node: m.n})
		inHits[m.n.ID] = true
	}
	if len(hits) == 0 {
		return nil
	}

	kitRank := map[string]int{}
	rank := 0
	for _, h := range res.Results {
		if h.Node == nil || h.Node.ID == "" {
			continue
		}
		if _, ok := kitRank[h.Node.ID]; ok {
			continue
		}
		rank++
		kitRank[h.Node.ID] = rank
	}
	kitTop := 1.0 / float64(rrfK+1)

	flowBoost := map[string]float64{}
	implBoost := map[string]float64{}
	testBoost := map[string]float64{}
	seedParents := map[string][]string{}
	credits := newQueryCredits(bmTerms)
	pathCache := map[string]float64{}

	scoreAll := func(applyGraph bool) {
		bm := bm25ScoresCached(hits, bmTerms, credits)
		var maxBM float64
		for _, h := range hits {
			if h.Node != nil && bm[h.Node.ID] > maxBM {
				maxBM = bm[h.Node.ID]
			}
		}
		var maxPath float64
		pathScore := make([]float64, len(hits))
		for i, h := range hits {
			if h.Node != nil {
				dir := filepath.Dir(h.Node.FilePath)
				score, ok := pathCache[dir]
				if !ok {
					score = directoryPrior(h.Node, bmTerms)
					pathCache[dir] = score
				}
				pathScore[i] = score
			}
			if pathScore[i] > maxPath {
				maxPath = pathScore[i]
			}
		}
		baseScores := make(map[string]float64, len(hits))
		hasMentionImpl := make(map[string]bool)
		for i, h := range hits {
			n := h.Node
			if n == nil {
				continue
			}
			bmN := 0.0
			if maxBM > 0 {
				bmN = bm[n.ID] / maxBM
			}
			pathN := 0.0
			if maxPath > 0 {
				pathN = pathScore[i] / maxPath
			}
			kitN := 0.0
			if r := kitRank[n.ID]; r > 0 {
				kitN = (1.0 / float64(rrfK+r)) / kitTop
			}
			// Base score is in [0, 0.85]. Exact identifier pins (+1.50) sit in
			// [1.50, 2.35], strictly above normalized matches (+0.45).
			score := 0.50*bmN + 0.15*pathN + 0.20*kitN
			switch {
			case defs[n.ID]:
				score += 1.50
			case normDefs[n.ID]:
				score += 0.45
			}
			if callers[n.ID] {
				if asksCalls {
					score += 2.0
				} else {
					score += 0.45
				}
			} else if normCallers[n.ID] {
				if asksCalls {
					score += 0.80
				} else {
					score += 0.30
				}
			}
			if asksImpl && mention[n.FilePath] > 0 && isDeclType(n.Type) {
				score += 0.70
				hasMentionImpl[n.ID] = true
			}
			if allowTestExpand && !mixedCodeTests && isTestNode(n) {
				score += 0.35
			}
			baseScores[n.ID] = score
			if !applyGraph {
				if skipsTests && isTestNode(n) {
					score *= 0.2
				} else if !allowTestExpand && isTestNode(n) && (!asksCalls || !callers[n.ID]) {
					score *= 0.7
				}
				hits[i].Score = score
			}
		}
		if applyGraph {
			for i, h := range hits {
				n := h.Node
				if n == nil {
					continue
				}
				base := baseScores[n.ID]
				graphBoost := 0.0
				if !defs[n.ID] {
					if fb := flowBoost[n.ID]; fb > 0 {
						if normDefs[n.ID] {
							extra := fb * 0.25
							if extra > 0.13 {
								extra = 0.13
							}
							graphBoost += extra
						} else {
							if fb > 0.48 {
								fb = 0.48
							}
							graphBoost += fb
						}
					}
					if ib := implBoost[n.ID]; ib > 0 {
						if asksImpl {
							if hasMentionImpl[n.ID] {
								if ib > 0.70 {
									graphBoost += ib - 0.70
								}
							} else {
								graphBoost += ib
							}
						} else if !normDefs[n.ID] {
							graphBoost += ib
						}
					}
					if allowTestExpand {
						if tb := testBoost[n.ID]; tb > 0 {
							graphBoost += tb
						}
					}
				}
				score := base
				if graphBoost > 0 {
					seedCeil := 0.0
					hasSeed := false
					for _, pid := range seedParents[n.ID] {
						if ps, ok := baseScores[pid]; ok && (!hasSeed || ps > seedCeil) {
							seedCeil = ps
							hasSeed = true
						}
					}
					if hasSeed {
						// Harmonic saturation strictly below the best seed that
						// produced this neighbour: never overtakes the seed and
						// preserves strict monotonicity in both base and boost.
						capScore := seedCeil - 0.01
						if base < capScore {
							gap := capScore - base
							score = base + (graphBoost*gap)/(graphBoost+gap)
						}
					} else {
						score = base + graphBoost
					}
				}
				if skipsTests && isTestNode(n) {
					score *= 0.2
				} else if !allowTestExpand && isTestNode(n) && (!asksCalls || !callers[n.ID]) {
					score *= 0.7
				}
				hits[i].Score = score
			}
		}
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].Score != hits[j].Score {
				return hits[i].Score > hits[j].Score
			}
			idi, idj := "", ""
			if hits[i].Node != nil {
				idi = hits[i].Node.ID
			}
			if hits[j].Node != nil {
				idj = hits[j].Node.ID
			}
			return idi < idj
		})
	}

	// Phase 1: initial lexical + BM25 + path + kit + pin ranking.
	scoreAll(false)

	// Phase 2: bounded 1-hop graph expansion from top-k non-test seeds (k <= 12).
	added := expandWhereGraph(
		ctx, store, query, hits, inHits, fileNodeByPath, ensure, opts, indexed,
		defs, callers, asksCalls, allowTestExpand, skipsTests, asksImpl, asksFlow,
		flowBoost, implBoost, testBoost, seedParents,
	)
	if len(added) > 0 {
		hits = append(hits, added...)
	}
	if len(added) > 0 || len(flowBoost) > 0 || len(implBoost) > 0 || len(testBoost) > 0 {
		scoreAll(true)
	}

	hits = collapseAndDiversify(hits)
	if mixedCodeTests {
		hits = balanceMixedTestFiles(hits, 10)
	}
	ranked := len(hits)
	limit := opts.Limit
	if limit <= 0 {
		limit = 15
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := *res
	out.Results = hits
	out.Ranked = ranked
	return &out
}

// expandWhereGraph follows bounded 1-hop edges from at most 12 top-ranked
// non-test seeds (Calls, Exposes, Consumes, Implements, Tests, and bounded
// ReferencesTo on distinctive symbols) without scanning the graph.
// Test-file expansion is strictly gated on allowTestExpand, high fan-out test
// files and hub code nodes are down-weighted by inverse degree, and seed
// parentage is recorded so expanded neighbours never outrank their seed.
func expandWhereGraph(
	ctx context.Context,
	store graph.Store,
	query string,
	hits []Hit,
	inHits map[string]bool,
	fileNodeByPath map[string]*graph.Node,
	ensure func(string) *graph.Node,
	opts HybridOptions,
	indexed bool,
	defs, callers map[string]bool,
	asksCalls, allowTestExpand, skipsTests, asksImpl, asksFlow bool,
	flowBoost, implBoost, testBoost map[string]float64,
	seedParents map[string][]string,
) []Hit {
	const (
		maxSeeds        = 12
		maxDefSeeds     = 6
		maxFileLookups  = 10
		maxRefSeeds     = 4
		maxDegreeChecks = 40
	)
	type seedItem struct {
		node   *graph.Node
		isDef  bool
		weight float64
		rank   int
	}
	var seeds []seedItem
	seedSeen := map[string]bool{}
	perFile := map[string]int{}
	// First, take up to maxDefSeeds pinned non-test definitions in score order.
	for _, h := range hits {
		if len(seeds) >= maxDefSeeds {
			break
		}
		n := h.Node
		if n == nil || !defs[n.ID] || seedSeen[n.ID] || isTestNode(n) {
			continue
		}
		seedSeen[n.ID] = true
		if n.FilePath != "" {
			perFile[n.FilePath]++
		}
		seeds = append(seeds, seedItem{node: n, isDef: true, weight: 1.0, rank: len(seeds)})
	}
	// Fill remaining seed slots with top diverse non-test candidates.
	for _, h := range hits {
		if len(seeds) >= maxSeeds {
			break
		}
		n := h.Node
		if n == nil || seedSeen[n.ID] || isTestNode(n) {
			continue
		}
		if n.FilePath != "" && perFile[n.FilePath] >= 2 {
			continue
		}
		seedSeen[n.ID] = true
		if n.FilePath != "" {
			perFile[n.FilePath]++
		}
		r := len(seeds)
		w := 1.0 - float64(r)*0.04
		if w < 0.45 {
			w = 0.45
		}
		seeds = append(seeds, seedItem{node: n, isDef: defs[n.ID], weight: w, rank: r})
	}
	if len(seeds) == 0 {
		return nil
	}

	var added []Hit
	addBoost := func(mp map[string]float64, id, seedID string, val, capVal float64) {
		if val <= 0 {
			return
		}
		cur := mp[id]
		if cur == 0 {
			cur = val
		} else {
			if val > cur {
				cur = val + 0.06
			} else {
				cur += 0.06
			}
		}
		if cur > capVal {
			cur = capVal
		}
		mp[id] = cur
		if seedID != "" && seedID != id {
			dup := false
			for _, old := range seedParents[id] {
				if old == seedID {
					dup = true
					break
				}
			}
			if !dup {
				seedParents[id] = append(seedParents[id], seedID)
			}
		}
	}
	acceptNeighbor := func(id string) *graph.Node {
		nb := ensure(id)
		if nb == nil || !whereAcceptForIntent(nb, opts, allowTestExpand) {
			return nil
		}
		if isTestNode(nb) && !allowTestExpand {
			return nil
		}
		if !inHits[nb.ID] {
			inHits[nb.ID] = true
			added = append(added, Hit{Node: nb})
		}
		return nb
	}

	degreeChecks := 0
	testFanoutCache := map[string]float64{}
	codeDegCache := map[string]float64{}
	testFanoutWeight := func(nb, seed *graph.Node) float64 {
		baseW, ok := testFanoutCache[nb.ID]
		if !ok {
			deg := 0
			if degreeChecks < maxDegreeChecks {
				degreeChecks++
				targets := map[string]bool{}
				if edges, err := store.GetEdges(ctx, nb.ID, graph.EdgeCalls); err == nil {
					for _, e := range edges {
						if e.SourceID == nb.ID && e.TargetID != nb.ID {
							targets[e.TargetID] = true
						}
					}
				}
				if edges, err := store.GetEdges(ctx, nb.ID, graph.EdgeTests); err == nil {
					for _, e := range edges {
						if e.SourceID == nb.ID && e.TargetID != nb.ID {
							targets[e.TargetID] = true
						}
					}
				}
				deg = len(targets)
			}
			if deg == 0 && nb.Properties != nil && nb.Properties["unresolved_calls"] != "" {
				for _, part := range strings.Split(nb.Properties["unresolved_calls"], ",") {
					if strings.TrimSpace(part) != "" {
						deg++
					}
				}
			}
			baseW = 1.0
			if deg > 4 {
				baseW = 1.0 / (1.0 + math.Log2(float64(deg)/4.0))
			}
			if !asksCalls && isHubTestPath(nb.FilePath, query) {
				baseW *= 0.45
			}
			testFanoutCache[nb.ID] = baseW
		}
		w := baseW
		if seed != nil && seed.FilePath != "" && nb.FilePath != "" {
			if filepath.Dir(filepath.ToSlash(nb.FilePath)) != filepath.Dir(filepath.ToSlash(seed.FilePath)) {
				w *= 0.65
			}
		}
		return w
	}
	codeDegreeWeight := func(nb *graph.Node, incoming bool) float64 {
		key := nb.ID + ":out"
		if incoming {
			key = nb.ID + ":in"
		}
		if w, ok := codeDegCache[key]; ok {
			return w
		}
		w := 1.0
		if degreeChecks < maxDegreeChecks {
			degreeChecks++
			if edges, err := store.GetEdges(ctx, nb.ID, graph.EdgeCalls); err == nil {
				seen := map[string]bool{}
				for _, e := range edges {
					if incoming {
						if e.TargetID == nb.ID && e.SourceID != nb.ID {
							seen[e.SourceID] = true
						}
					} else {
						if e.SourceID == nb.ID && e.TargetID != nb.ID {
							seen[e.TargetID] = true
						}
					}
				}
				if deg := len(seen); deg > 8 {
					w = 1.0 / (1.0 + math.Log2(float64(deg)/8.0))
				}
			}
		}
		codeDegCache[key] = w
		return w
	}

	checkedFiles := map[string]bool{}
	fileLookups := 0
	refLookups := 0
	refStore, hasRefs := store.(whereNames)

	for _, s := range seeds {
		n := s.node
		// 1. EdgeCalls (bounded fan-out).
		// Implementors queries without flow/call/test intent skip call expansion
		// so original implementors stay strictly above non-implementor callers.
		if !asksImpl || asksFlow || asksCalls || allowTestExpand {
			if edges, err := store.GetEdges(ctx, n.ID, graph.EdgeCalls); err == nil && len(edges) > 0 {
				edgeCap := 40
				if s.isDef && (asksCalls || allowTestExpand || asksFlow) {
					edgeCap = 60
				}
				if len(edges) <= edgeCap {
					for _, e := range edges {
						if e.SourceID == n.ID && e.TargetID != n.ID {
							// Outgoing call: seed -> callee (never expand to tests).
							if !asksFlow && (!s.isDef || asksImpl) {
								continue
							}
							if asksFlow && s.rank >= 10 && !s.isDef {
								continue
							}
							nb := acceptNeighbor(e.TargetID)
							if nb == nil || isTestNode(nb) {
								continue
							}
							dw := codeDegreeWeight(nb, true)
							b := 0.28 * s.weight * dw
							if asksFlow || s.isDef {
								b = 0.36 * s.weight * dw
								if nb.Package != "" && n.Package != "" && nb.Package != n.Package {
									b += 0.06 * dw
								} else if nb.FilePath != "" && n.FilePath != "" && filepath.Dir(nb.FilePath) != filepath.Dir(n.FilePath) {
									b += 0.04 * dw
								}
							}
							addBoost(flowBoost, nb.ID, n.ID, b, 0.45)
						} else if e.TargetID == n.ID && e.SourceID != n.ID {
							// Incoming call: caller -> seed.
							nb := acceptNeighbor(e.SourceID)
							if nb == nil {
								continue
							}
							if s.isDef && asksCalls && (!isTestNode(nb) || allowTestExpand) {
								callers[nb.ID] = true
							}
							if isTestNode(nb) {
								if !allowTestExpand {
									continue
								}
								fw := testFanoutWeight(nb, n)
								tb := 0.55 * s.weight * fw
								if s.isDef {
									tb = 0.95 * s.weight * fw
								}
								if asksImpl {
									tb *= 0.55
								}
								addBoost(testBoost, nb.ID, n.ID, tb, 1.10)
								continue
							}
							if !asksFlow && (!s.isDef || asksImpl) && (asksImpl || s.rank >= 4) {
								continue
							}
							dw := codeDegreeWeight(nb, false)
							b := 0.15 * s.weight * dw
							if asksFlow || s.isDef {
								b = 0.32 * s.weight * dw
							} else if n.FilePath != "" && nb.FilePath != "" && filepath.Dir(filepath.ToSlash(nb.FilePath)) == filepath.Dir(filepath.ToSlash(n.FilePath)) {
								b = 0.26 * s.weight * dw
							}
							addBoost(flowBoost, nb.ID, n.ID, b, 0.45)
						}
					}
				}
			}
		}

		// 2. EdgeExposes & EdgeConsumes (cross-service API boundaries).
		for _, et := range []graph.EdgeType{graph.EdgeExposes, graph.EdgeConsumes} {
			edges, err := store.GetEdges(ctx, n.ID, et)
			if err != nil || len(edges) == 0 || len(edges) > 40 {
				continue
			}
			for _, e := range edges {
				otherID := e.TargetID
				if otherID == n.ID {
					otherID = e.SourceID
				}
				if otherID == n.ID {
					continue
				}
				nb := acceptNeighbor(otherID)
				if nb == nil {
					continue
				}
				b := 0.35 * s.weight
				if asksFlow {
					b = 0.45 * s.weight
				}
				addBoost(flowBoost, nb.ID, n.ID, b, 0.48)
			}
		}

		// 3. EdgeImplements (implementors and impact queries).
		if asksImpl || s.isDef {
			if edges, err := store.GetEdges(ctx, n.ID, graph.EdgeImplements); err == nil && len(edges) > 0 && len(edges) <= 60 {
				for _, e := range edges {
					if e.TargetID != n.ID || e.SourceID == n.ID {
						continue
					}
					nb := acceptNeighbor(e.SourceID)
					if nb == nil {
						continue
					}
					if asksImpl {
						ib := 0.80 * s.weight
						if s.isDef {
							ib = 1.10 * s.weight
						}
						addBoost(implBoost, nb.ID, n.ID, ib, 1.20)
					} else {
						addBoost(implBoost, nb.ID, n.ID, 0.35*s.weight, 0.42)
					}
				}
			}
		}

		// 4. EdgeTests (symbol-level and file-level coverage for test queries).
		if allowTestExpand {
			if edges, err := store.GetEdges(ctx, n.ID, graph.EdgeTests); err == nil && len(edges) > 0 && len(edges) <= 60 {
				for _, e := range edges {
					if e.TargetID != n.ID || e.SourceID == n.ID {
						continue
					}
					nb := acceptNeighbor(e.SourceID)
					if nb == nil {
						continue
					}
					fw := testFanoutWeight(nb, n)
					tb := 0.65 * s.weight * fw
					if s.isDef {
						tb = 1.05 * s.weight * fw
					}
					if asksImpl {
						tb *= 0.55
					}
					addBoost(testBoost, nb.ID, n.ID, tb, 1.15)
				}
			}
			// Follow file-level EdgeTests (e.g. TestFile -> File in Python/TS/Go).
			if n.FilePath != "" && !checkedFiles[n.FilePath] && fileLookups < maxFileLookups {
				checkedFiles[n.FilePath] = true
				fileLookups++
				fn := fileNodeByPath[n.FilePath]
				if indexed {
					// The old full scan assigned this map repeatedly, so the last
					// visible file node wins. Matching-text candidates may omit it.
					external := false
					if fn != nil {
						_, e := store.GetNode(ctx, fn.ID)
						external = e != nil
					}
					if !external {
						if fns, e := store.QueryNodes(ctx, graph.NodeFilter{FilePath: n.FilePath, Type: graph.NodeFile}); e == nil {
							for _, f := range fns {
								if winner, e := store.GetNode(ctx, f.ID); e == nil && winner != nil && winner.Type == graph.NodeFile && winner.FilePath == n.FilePath {
									fn = winner
								}
							}
						}
					}
				} else if fn == nil {
					if fns, err := store.QueryNodes(ctx, graph.NodeFilter{FilePath: n.FilePath, Type: graph.NodeFile}); err == nil && len(fns) > 0 {
						fn = fns[0]
					}
				}
				if fn != nil && fn.ID != n.ID {
					if edges, err := store.GetEdges(ctx, fn.ID, graph.EdgeTests); err == nil && len(edges) > 0 && len(edges) <= 40 {
						for _, e := range edges {
							if e.TargetID != fn.ID || e.SourceID == fn.ID {
								continue
							}
							nb := acceptNeighbor(e.SourceID)
							if nb == nil {
								continue
							}
							fw := testFanoutWeight(nb, n)
							tb := 0.60 * s.weight * fw
							if s.isDef {
								tb = 0.95 * s.weight * fw
							}
							if asksImpl {
								tb *= 0.55
							}
							addBoost(testBoost, nb.ID, n.ID, tb, 1.15)
						}
					}
				}
			}
		}

		// 5. Bounded ReferencesTo for top distinctive non-generic symbol seeds
		// (e.g. constants like PropIsTranscript or EdgeDuplicateOf whose readers
		// aren't connected by EdgeCalls). Skipped on pure implementor queries.
		if hasRefs && (!asksImpl || asksFlow) && s.rank < 4 && refLookups < maxRefSeeds && !s.isDef && len(n.Name) >= 5 && !isGenericSymbolName(n.Name) && n.Type != graph.NodeFile && n.Type != graph.NodeTestFile {
			refLookups++
			if refs, err := refStore.ReferencesTo(ctx, n.Name); err == nil && len(refs) > 0 && len(refs) <= 25 {
				for _, e := range refs {
					if !refKindUseful(e.Kind) || e.NodeID == "" || e.NodeID == n.ID {
						continue
					}
					if !allowTestExpand && isTestPath(e.FilePath) {
						continue
					}
					nb := acceptNeighbor(e.NodeID)
					if nb == nil {
						continue
					}
					if isTestNode(nb) {
						if !allowTestExpand {
							continue
						}
						fw := testFanoutWeight(nb, n)
						tb := 0.55 * s.weight * fw
						if asksImpl {
							tb *= 0.55
						}
						addBoost(testBoost, nb.ID, n.ID, tb, 1.10)
					} else {
						dw := codeDegreeWeight(nb, false)
						addBoost(flowBoost, nb.ID, n.ID, 0.25*s.weight*dw, 0.35)
					}
				}
			}
		}
	}
	return added
}

func isHubTestPath(path, query string) bool {
	if path == "" {
		return false
	}
	lowQ := strings.ToLower(query)
	for _, seg := range strings.Split(strings.ToLower(filepath.ToSlash(path)), "/") {
		switch seg {
		case "e2e", "bench", "benchmarks", "integration":
			if !strings.Contains(lowQ, seg) {
				return true
			}
		}
	}
	return false
}

func isGenericSymbolName(name string) bool {
	switch strings.ToLower(name) {
	case "close", "start", "stop", "parse", "write", "store", "index",
		"error", "string", "value", "state", "status", "check", "match",
		"matches", "handle", "handler", "execute", "create", "update",
		"delete", "remove", "build", "render", "format", "config", "options",
		"client", "server", "helper", "default", "context", "result",
		"response", "request", "logger", "setup", "reset", "clear", "flush",
		"clone", "merge", "split", "encode", "decode", "marshal", "unmarshal",
		"register", "apply", "query", "search", "process", "validate":
		return true
	default:
		return false
	}
}

func whereIntent(query string) (calls, tests, skipTests, impl, flow bool) {
	low := strings.ToLower(query)
	for _, phrase := range []string{
		"non-test", "non test", "outside tests", "outside test",
		"excluding tests", "exclude tests", "without tests", "without test",
		"except tests", "not tests",
	} {
		if strings.Contains(low, phrase) {
			skipTests = true
			break
		}
	}
	calls = hasWordPrefix(query, "call")
	tests = !skipTests && hasWordPrefix(query, "test")
	impl = hasWordPrefix(query, "implement")
	if strings.Contains(low, "end-to-end") || strings.Contains(low, "end to end") {
		flow = true
	} else {
		for _, stem := range []string{"trace", "flow", "pipeline", "stage", "lifecycle", "expose", "consume", "endpoint", "route", "handoff", "downstream", "upstream"} {
			if hasWordPrefix(query, stem) {
				flow = true
				break
			}
		}
	}
	return
}

func hasWordPrefix(query, stem string) bool {
	for _, f := range strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if f == stem || strings.HasPrefix(f, stem) {
			return true
		}
	}
	return false
}

// QueryAsksTests reports whether the query asks for tests (and does not
// explicitly exclude them).
func QueryAsksTests(query string) bool {
	_, tests, skipTests, _, _ := whereIntent(query)
	return tests && !skipTests
}

// QueryAsksCodeWithTests reports whether a query that asks for tests is also
// asking about production code behavior, locations, implementations, or callers
// (e.g. "Where does X handle Y, how does it rebuild, and which test covers it?"),
// as opposed to a pure test-discovery query ("Which tests cover X?").
func QueryAsksCodeWithTests(query string) bool {
	_, tests, skipTests, asksImpl, asksFlow := whereIntent(query)
	if !tests || skipTests {
		return false
	}
	words := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	norm := " " + strings.Join(words, " ") + " "
	hasCodeClause := false
	for _, phrase := range []string{
		" call site ", " call sites ", " who calls ", " what calls ",
		" which callers ", " callers of ",
		" and which test", " and what test", " and from test", " plus test",
		" how does ", " how do ", " how is ", " how are ",
	} {
		if strings.Contains(norm, phrase) {
			hasCodeClause = true
			break
		}
	}
	if !hasCodeClause && strings.Contains(norm, " including ") && strings.Contains(norm, " test") {
		hasCodeClause = true
	}
	if !hasCodeClause {
		for _, phrase := range []string{" where does ", " where do ", " where is ", " where are "} {
			rest := norm
			for {
				idx := strings.Index(rest, phrase)
				if idx < 0 {
					break
				}
				after := rest[idx+len(phrase):]
				if !strings.HasPrefix(after, "the test") &&
					!strings.HasPrefix(after, "test") &&
					!strings.HasPrefix(after, "unit test") &&
					!strings.HasPrefix(after, "integration test") {
					hasCodeClause = true
					break
				}
				rest = after
			}
			if hasCodeClause {
				break
			}
		}
	}
	if hasCodeClause {
		return true
	}
	// Queries that open by asking for tests ("which tests cover the sync pipeline?")
	// are pure test queries even when the subject contains words like "pipeline"
	// or "implementation".
	for _, lead := range []string{
		" which test", " what test", " tests for ", " test for ",
		" find test", " list test", " unit test", " integration test",
		" which unit test", " which integration test", " which golden ",
	} {
		if strings.HasPrefix(norm, lead) {
			return false
		}
	}
	return asksImpl || asksFlow
}

// balanceMixedTestFiles ensures that for a mixed code+test query, test files
// occupy at most half of the top `window` distinct files so production code
// answers are not crowded out by tests. Deferred test files remain immediately
// after the window, and if fewer than window-maxTests non-test files exist,
// deferred test files backfill the remaining slots.
func balanceMixedTestFiles(hits []Hit, window int) []Hit {
	if window < 2 || len(hits) == 0 {
		return hits
	}
	type fileGroup struct {
		key  string
		test bool
		hits []Hit
	}
	var groups []*fileGroup
	byKey := map[string]*fileGroup{}
	for _, h := range hits {
		if h.Node == nil {
			continue
		}
		k := "i:" + h.Node.ID
		if h.Node.FilePath != "" {
			k = "p:" + h.Node.FilePath
		}
		g := byKey[k]
		if g == nil {
			g = &fileGroup{key: k, test: isTestNode(h.Node)}
			byKey[k] = g
			groups = append(groups, g)
		}
		g.hits = append(g.hits, h)
	}
	maxTests := window / 2
	var top, deferred []*fileGroup
	tests := 0
	for _, g := range groups {
		if len(top) < window {
			if g.test && tests >= maxTests {
				deferred = append(deferred, g)
				continue
			}
			if g.test {
				tests++
			}
			top = append(top, g)
			continue
		}
		deferred = append(deferred, g)
	}
	if len(top) < window && len(deferred) > 0 {
		need := window - len(top)
		if need > len(deferred) {
			need = len(deferred)
		}
		top = append(top, deferred[:need]...)
		deferred = deferred[need:]
	}
	out := make([]Hit, 0, len(hits))
	for _, g := range top {
		out = append(out, g.hits...)
	}
	for _, g := range deferred {
		out = append(out, g.hits...)
	}
	return out
}

func parseIdents(idents []string) []identQ {
	var out []identQ
	seen := map[string]bool{}
	for _, id := range idents {
		id = strings.Trim(id, "`")
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		iq := identQ{full: id, name: id}
		if i := strings.LastIndex(id, "."); i > 0 && i < len(id)-1 {
			iq.qual = id[:i]
			iq.name = id[i+1:]
		}
		iq.canon = canonicalIdent(iq.name)
		iq.multi = len(Tokenize(iq.name)) >= 2
		out = append(out, iq)
	}
	return out
}

func nodeNamesIdent(n *graph.Node, iq identQ) bool {
	if n == nil {
		return false
	}
	if n.Name == iq.name || n.Name == iq.full || n.QualifiedName == iq.full || n.QualifiedName == iq.name {
		return true
	}
	return iq.name != "" && strings.HasSuffix(n.QualifiedName, "."+iq.name)
}

func nodeMatchesCanonIdent(n *graph.Node, iq identQ) bool {
	if n == nil || iq.canon == "" {
		return false
	}
	if canonicalIdent(n.Name) == iq.canon {
		return true
	}
	if i := strings.LastIndex(n.QualifiedName, "."); i >= 0 && i < len(n.QualifiedName)-1 {
		if canonicalIdent(n.QualifiedName[i+1:]) == iq.canon {
			return true
		}
	}
	return false
}

func nodeQualOK(n *graph.Node, iq identQ) bool {
	if iq.qual == "" || n == nil {
		return true
	}
	q := strings.ToLower(iq.qual)
	blob := strings.ToLower(n.Package + " " + n.QualifiedName + " " + filepath.ToSlash(n.FilePath))
	return strings.Contains(blob, q)
}

func refMatches(e embedded.FileIndexEntry, iq identQ) bool {
	if e.Name != iq.name && e.Name != iq.full && e.Qual != iq.full {
		return false
	}
	if iq.qual == "" {
		return true
	}
	if e.Name == iq.full || strings.EqualFold(e.Qual, iq.full) {
		return true
	}
	if e.Name != iq.name {
		return false
	}
	if strings.EqualFold(e.Qual, iq.qual) || strings.Contains(strings.ToLower(e.Qual), strings.ToLower(iq.qual)) {
		return true
	}
	imp := strings.ToLower(e.ImportPath)
	q := strings.ToLower(iq.qual)
	return imp == q || strings.HasSuffix(imp, "/"+q)
}

func refKindUseful(kind string) bool {
	switch kind {
	case "call", "reference", "unresolved_calls", "implements":
		return true
	default:
		return false
	}
}

func listHas(list, name string) bool {
	if name == "" || list == "" {
		return false
	}
	for _, part := range strings.Split(list, ",") {
		if strings.TrimSpace(part) == name {
			return true
		}
	}
	return false
}

func whereAcceptForIntent(n *graph.Node, opts HybridOptions, allowTestFiles bool) bool {
	return layers.WhereEligible(n, allowTestFiles) && acceptNode(n, opts)
}

func isDeclType(t graph.NodeType) bool {
	switch t {
	case graph.NodeStruct, graph.NodeClass, graph.NodeInterface, graph.NodeEnum, graph.NodeType_:
		return true
	default:
		return false
	}
}

func isTestNode(n *graph.Node) bool {
	if n == nil {
		return false
	}
	if n.Type == graph.NodeTestFunction || n.Type == graph.NodeTestFile {
		return true
	}
	return isTestPath(n.FilePath)
}

func isTestPath(path string) bool {
	path = filepath.ToSlash(path)
	base := path
	if i := strings.LastIndex(path, "/"); i >= 0 {
		base = path[i+1:]
	}
	low := strings.ToLower(base)
	switch {
	case strings.HasSuffix(low, "_test.go"),
		strings.HasSuffix(low, "_test.py"),
		strings.HasPrefix(low, "test_") && strings.HasSuffix(low, ".py"),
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
	for _, seg := range strings.Split(strings.ToLower(path), "/") {
		switch seg {
		case "testdata", "test", "tests", "testing", "__tests__", "spec", "specs":
			return true
		}
	}
	return false
}
