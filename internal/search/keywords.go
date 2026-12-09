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
var synonymGroups = [][]string{
	{"rebuild", "rebuilt", "reindex"},
	{"init", "initialize"},
	{"config", "settings"},
	{"auth", "authentication"},
	{"delete", "remove"},
	{"create", "new", "add"},
	{"handler", "handle", "route"},
}

var hyphenated = regexp.MustCompile(`([A-Za-z])-([A-Za-z])`)

func canonSynonym(term string) string {
	for _, g := range synonymGroups {
		for _, w := range g {
			if w == term {
				return g[0]
			}
		}
	}
	return ""
}

// retrievalSynonym is a group member long enough to search for on its own.
// "new" and "add" would admit every constructor.
func retrievalSynonym(term string) bool {
	return len(term) >= 5 && term != "new" && term != "add"
}

func lightStem(w string) string {
	if len(w) < 5 {
		return w
	}
	switch {
	case strings.HasSuffix(w, "ing") && len(w)-3 >= 4:
		stem := strings.TrimSuffix(w, "ing")
		if len(stem) >= 2 && stem[len(stem)-1] == stem[len(stem)-2] {
			stem = stem[:len(stem)-1]
		}
		if len(stem) >= 4 {
			return stem
		}
	case strings.HasSuffix(w, "ied") && len(w)-3 >= 3:
		return strings.TrimSuffix(w, "ied") + "y"
	case strings.HasSuffix(w, "ed") && len(w) >= 6 && w[len(w)-3] == 'e':
		// "changed" → "change"
		return w[:len(w)-1]
	case strings.HasSuffix(w, "ed") && len(w)-2 >= 4:
		return strings.TrimSuffix(w, "ed")
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && len(w)-1 >= 4:
		return strings.TrimSuffix(w, "s")
	}
	return w
}

func tokensMatch(term, token string) bool {
	if term == token || lightStem(term) == lightStem(token) {
		return true
	}
	ct, ck := canonSynonym(term), canonSynonym(token)
	return ct != "" && ct == ck
}

func countMatches(tokens []string, term string) float64 {
	n := 0.0
	for _, tok := range tokens {
		if tokensMatch(term, tok) {
			n++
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

// identifiers are CamelCase, snake_case, dotted, or backticked tokens.
// A single capitalised word is ordinary prose and is not one.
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
	for _, id := range idents {
		for _, n := range lookupExact(ctx, store, id) {
			if n == nil || !acceptNode(n, opts) {
				continue
			}
			hits = addHit(hits, Hit{Node: n})
			pins[n.ID] = true
		}
	}

	hits = scoreHits(hits, terms, shares, oldScore, pins)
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

func scoreHits(hits []Hit, terms []string, shares, oldScore map[string]float64, pins map[string]bool) []Hit {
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
		score := 0.20*old + 0.50*bmN + 0.15*pathN + 0.15*rrfN
		if pins[h.Node.ID] {
			score += 1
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
	out := map[string]float64{}
	if len(terms) == 0 || len(hits) == 0 {
		return out
	}
	type fields struct {
		name, qual, doc, calls []string
		dl                     float64
	}
	docs := make([]fields, len(hits))
	var sumDL float64
	nDoc := 0
	for i, h := range hits {
		if h.Node == nil {
			continue
		}
		f := nodeFields(h.Node)
		docs[i] = f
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
	for _, term := range terms {
		df := 0
		tf := make([]float64, len(hits))
		for i, h := range hits {
			if h.Node == nil {
				continue
			}
			f := docs[i]
			w := 3*countMatches(f.name, term) + 2*countMatches(f.qual, term) + countMatches(f.doc, term) + 0.5*countMatches(f.calls, term)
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
			norm := 1 - bm25B + bm25B*docs[i].dl/avg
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
		f.calls = Tokenize(n.Properties["unresolved_calls"])
	}
	f.dl = float64(len(f.name) + len(f.qual) + len(f.doc) + len(f.calls))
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
}

// rankWhere scores a where question over the graph, not only the names the
// kit already matched. Nil means the caller should keep the ordinary ranking.
func rankWhere(ctx context.Context, store graph.Store, query string, res *HybridResult, opts HybridOptions, idents, extras, terms []string) *HybridResult {
	nodes, err := store.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil || len(nodes) == 0 {
		return nil
	}
	byID := make(map[string]*graph.Node, len(nodes))
	for _, n := range nodes {
		if n != nil && n.ID != "" {
			byID[n.ID] = n
		}
	}
	for _, h := range res.Results {
		if h.Node != nil && h.Node.ID != "" && byID[h.Node.ID] == nil {
			byID[h.Node.ID] = h.Node
			nodes = append(nodes, h.Node)
		}
	}
	ensure := func(id string) *graph.Node {
		if n := byID[id]; n != nil {
			return n
		}
		n, err := store.GetNode(ctx, id)
		if err != nil || n == nil || n.ID == "" {
			return nil
		}
		byID[n.ID] = n
		nodes = append(nodes, n)
		return n
	}

	asksCalls, asksTests, skipsTests, asksImpl := whereIntent(query)
	ids := parseIdents(idents)
	defs := map[string]bool{}
	callers := map[string]bool{}
	mention := map[string]int{}
	noteFile := func(path string) {
		if path != "" {
			mention[path]++
		}
	}
	for _, n := range nodes {
		if !whereAccept(n, opts) {
			continue
		}
		for _, iq := range ids {
			if nodeNamesIdent(n, iq) && nodeQualOK(n, iq) {
				defs[n.ID] = true
			}
			if n.Properties != nil && iq.name != "" && listHas(n.Properties["unresolved_calls"], iq.name) && nodeQualOK(n, iq) {
				callers[n.ID] = true
				noteFile(n.FilePath)
			}
		}
	}
	if idx, ok := store.(whereNames); ok {
		for _, iq := range ids {
			for _, key := range []string{iq.name, iq.full} {
				if key == "" {
					continue
				}
				refs, err := idx.ReferencesTo(ctx, key)
				if err != nil {
					continue
				}
				for _, e := range refs {
					if !refKindUseful(e.Kind) || !refMatches(e, iq) {
						continue
					}
					if n := ensure(e.NodeID); n != nil && whereAccept(n, opts) {
						callers[n.ID] = true
						noteFile(n.FilePath)
					}
					noteFile(e.FilePath)
				}
				syms, err := idx.SymbolsNamed(ctx, key)
				if err != nil {
					continue
				}
				for _, e := range syms {
					n := ensure(e.NodeID)
					if n == nil || !whereAccept(n, opts) || !nodeNamesIdent(n, iq) {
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
	}

	termsAll := append([]string{}, terms...)
	seenTerm := map[string]bool{}
	for _, t := range terms {
		seenTerm[t] = true
	}
	for _, t := range extras {
		if !seenTerm[t] {
			seenTerm[t] = true
			termsAll = append(termsAll, t)
		}
	}
	forms := map[string][]string{}
	for _, t := range termsAll {
		fs := []string{t}
		if s := lightStem(t); s != t && len(s) >= 4 {
			fs = append(fs, s)
		}
		forms[t] = fs
	}

	df := map[string]int{}
	type matchedNode struct {
		n    *graph.Node
		hits int
		rare bool
	}
	var matched []matchedNode
	for _, n := range nodes {
		if !whereAccept(n, opts) {
			continue
		}
		blob := strings.ToLower(strings.Join([]string{n.Name, n.QualifiedName, n.FilePath, n.Signature, n.DocComment, prop(n, "unresolved_calls")}, " "))
		hitsN := 0
		for _, t := range termsAll {
			ok := false
			for _, f := range forms[t] {
				if strings.Contains(blob, f) {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
			hitsN++
			df[t]++
		}
		if hitsN > 0 || defs[n.ID] || callers[n.ID] {
			matched = append(matched, matchedNode{n, hitsN, defs[n.ID] || callers[n.ID]})
		}
	}
	if len(matched) == 0 {
		return nil
	}
	rareCut := len(nodes) / 8
	if rareCut < 40 {
		rareCut = 40
	}
	for i := range matched {
		if matched[i].rare || matched[i].hits >= 2 {
			continue
		}
		n := matched[i].n
		blob := strings.ToLower(n.Name + " " + n.QualifiedName + " " + n.FilePath + " " + n.DocComment)
		for _, t := range termsAll {
			if df[t] == 0 || df[t] > rareCut {
				continue
			}
			for _, f := range forms[t] {
				if strings.Contains(blob, f) {
					matched[i].rare = true
					break
				}
			}
			if matched[i].rare {
				break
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
	for _, m := range matched {
		if !m.rare && m.hits < 2 && !defs[m.n.ID] && !callers[m.n.ID] {
			continue
		}
		if len(hits) >= candidateCap && !defs[m.n.ID] && !callers[m.n.ID] {
			continue
		}
		hits = append(hits, Hit{Node: m.n})
	}
	if len(hits) == 0 {
		return nil
	}

	bm := bm25Scores(hits, termsAll)
	var maxBM float64
	for _, h := range hits {
		if h.Node != nil && bm[h.Node.ID] > maxBM {
			maxBM = bm[h.Node.ID]
		}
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
	var maxPath float64
	pathScore := make([]float64, len(hits))
	for i, h := range hits {
		pathScore[i] = directoryPrior(h.Node, termsAll)
		if pathScore[i] > maxPath {
			maxPath = pathScore[i]
		}
	}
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
		score := 0.50*bmN + 0.15*pathN + 0.20*kitN
		if defs[n.ID] {
			score += 1
		}
		if callers[n.ID] {
			if asksCalls {
				score += 1.6
			} else {
				score += 0.45
			}
		}
		if asksImpl && mention[n.FilePath] > 0 && isDeclType(n.Type) {
			score += 0.7
		}
		if asksTests && isTestPath(n.FilePath) {
			score += 0.35
		}
		if skipsTests && isTestPath(n.FilePath) {
			score *= 0.2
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
	hits = collapseAndDiversify(hits)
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

func whereIntent(query string) (calls, tests, skipTests, impl bool) {
	skipTests = strings.Contains(strings.ToLower(query), "non-test") || strings.Contains(strings.ToLower(query), "non test")
	calls = hasWordPrefix(query, "call")
	tests = !skipTests && hasWordPrefix(query, "test")
	impl = hasWordPrefix(query, "implement")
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

func prop(n *graph.Node, key string) string {
	if n == nil || n.Properties == nil {
		return ""
	}
	return n.Properties[key]
}

func whereAccept(n *graph.Node, opts HybridOptions) bool {
	if n == nil {
		return false
	}
	switch n.Type {
	case graph.NodeFunction, graph.NodeMethod, graph.NodeClass, graph.NodeStruct,
		graph.NodeInterface, graph.NodeEnum, graph.NodeType_, graph.NodeConstant,
		graph.NodeVariable, graph.NodeTestFunction, graph.NodeFile,
		graph.NodeAPIEndpoint, graph.NodeService, graph.NodeDBModel:
	default:
		return false
	}
	return acceptNode(n, opts)
}

func isDeclType(t graph.NodeType) bool {
	switch t {
	case graph.NodeStruct, graph.NodeClass, graph.NodeInterface, graph.NodeEnum, graph.NodeType_:
		return true
	default:
		return false
	}
}

func isTestPath(path string) bool {
	path = filepath.ToSlash(path)
	base := path
	if i := strings.LastIndex(path, "/"); i >= 0 {
		base = path[i+1:]
	}
	if strings.HasSuffix(base, "_test.go") {
		return true
	}
	for _, seg := range strings.Split(path, "/") {
		switch seg {
		case "testdata", "test", "tests", "testing":
			return true
		}
	}
	return false
}
