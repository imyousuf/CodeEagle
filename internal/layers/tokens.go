package layers

import (
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
	"sort"
	"strings"
	"unicode"
)

type SearchProbe struct {
	Kind, Value string
	Prefix      bool
}

// Long tokens use a bounded prefix bucket. Acquisition may over-select that
// bucket; the unchanged matcher checks full text before scoring any node.
func SearchBucket(value string) string {
	if len(value) > 256 {
		return value[:256]
	}
	return value
}

// EachSearchToken emits the lower-case word and identifier tokens used by
// where ranking. Index writers and query ranking share these splitting rules;
// stemming and synonym expansion are separate from token boundaries.
func EachSearchToken(s string, fn func(string)) {
	if s == "" {
		return
	}
	var buf [64]rune
	cur := buf[:0]
	flush := func() {
		if len(cur) > 0 {
			fn(strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	runes := []rune(s)
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
}

var SearchSynonymGroups = [][]string{
	{"rebuild", "rebuilt", "reindex"},
	{"init", "initialize"},
	{"config", "settings"},
	{"auth", "authentication"},
	{"delete", "remove"},
	{"create", "new", "add"},
	{"handler", "handle", "route"},
}

func SearchSynonym(term string) string {
	for _, g := range SearchSynonymGroups {
		for _, w := range g {
			if w == term {
				return g[0]
			}
		}
	}
	return ""
}

func SearchStem(w string) string {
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
	case strings.HasSuffix(w, "ies") && len(w)-3 >= 3:
		return strings.TrimSuffix(w, "ies") + "y"
	case strings.HasSuffix(w, "ed") && len(w) >= 6 && w[len(w)-3] == 'e':
		return w[:len(w)-1]
	case strings.HasSuffix(w, "ed") && len(w)-2 >= 4:
		stem := strings.TrimSuffix(w, "ed")
		if len(stem) >= 5 && stem[len(stem)-1] == stem[len(stem)-2] {
			stem = stem[:len(stem)-1]
		}
		return stem
	case strings.HasSuffix(w, "es") && len(w)-2 >= 4:
		stem := strings.TrimSuffix(w, "es")
		if strings.HasSuffix(stem, "ch") || strings.HasSuffix(stem, "sh") || strings.HasSuffix(stem, "ss") || strings.HasSuffix(stem, "x") || strings.HasSuffix(stem, "z") {
			return stem
		}
		return strings.TrimSuffix(w, "s")
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && len(w)-1 >= 4:
		return strings.TrimSuffix(w, "s")
	}
	return w
}

func SearchStemSynonym(stem string) string {
	if c := SearchSynonym(stem); c != "" {
		return c
	}
	if len(stem) >= 4 {
		if c := SearchSynonym(stem + "e"); c != "" {
			return c
		}
	}
	return ""
}

// EachSearchField is the single source for fields scored by where. Core
// fields participate in rare-term admission; signature/call metadata do not.
func EachSearchField(n *graph.Node, visit func(string, bool)) {
	for _, s := range []string{n.Name, n.QualifiedName, n.Package, n.FilePath, n.DocComment} {
		visit(s, true)
	}
	visit(n.Signature, false)
	for _, key := range []string{"path", "full_path", "http_method", "handler", "prefix", graph.PropArchRole, "implements", "bases"} {
		visit(n.Properties[key], true)
	}
	for _, key := range []string{"unresolved_calls", "fields", "methods", "receiver", "class"} {
		visit(n.Properties[key], false)
	}
}

// SearchLookupValues supplies a lossless superset of text and identifier
// candidates. Query ranking still applies its existing qualifiers and filters.
func SearchLookupValues(n *graph.Node) map[string][]string {
	sets := map[string]map[string]bool{}
	add := func(kind, value string) {
		value = SearchBucket(value)
		if value == "" {
			return
		}
		if sets[kind] == nil {
			sets[kind] = map[string]bool{}
		}
		sets[kind][value] = true
	}
	EachSearchField(n, func(s string, core bool) {
		EachSearchToken(s, func(tok string) {
			add("where-word", tok)
			stem := SearchStem(tok)
			add("where-stem", stem)
			add("where-syn", SearchSynonym(tok))
			add("where-syn", SearchStemSynonym(stem))
			if core {
				add("core-word", tok)
				add("core-stem", stem)
				add("core-syn", SearchSynonym(tok))
				add("core-syn", SearchStemSynonym(stem))
			}
		})
	})
	add("meta-all", "1")
	add("meta-type", string(n.Type))
	add("meta-language", strings.ToLower(n.Language))
	add("kw-package", n.Package)
	for _, tok := range kitsearch.Tokenize(n.Name) {
		add("kw-word", tok)
	}
	if WhereEligible(n, false) {
		add("meta-where", "base")
	}
	if n.Type == graph.NodeTestFile {
		add("meta-where", "test-file")
	}
	add("where-name", n.Name)
	add("where-name", n.QualifiedName)
	short := n.QualifiedName
	if i := strings.LastIndex(short, "."); i >= 0 {
		short = short[i+1:]
	}
	add("where-name", short)
	add("where-canon", strings.Join(kitsearch.Tokenize(n.Name), ""))
	if strings.Contains(n.QualifiedName, ".") {
		add("where-canon", strings.Join(kitsearch.Tokenize(short), ""))
	}
	for _, call := range strings.Split(n.Properties["unresolved_calls"], ",") {
		add("where-call", strings.TrimSpace(call))
	}
	out := map[string][]string{}
	for kind, values := range sets {
		for value := range values {
			out[kind] = append(out[kind], value)
		}
		sort.Strings(out[kind])
	}
	return out
}

// WhereEligible is shared by bitmap admission and the unchanged ranker.
func WhereEligible(n *graph.Node, allowTestFiles bool) bool {
	if n == nil {
		return false
	}
	switch n.Type {
	case graph.NodeFunction, graph.NodeMethod, graph.NodeClass, graph.NodeStruct,
		graph.NodeInterface, graph.NodeEnum, graph.NodeType_, graph.NodeConstant,
		graph.NodeVariable, graph.NodeTestFunction, graph.NodeFile,
		graph.NodeAPIEndpoint, graph.NodeService, graph.NodeDBModel:
		return true
	case graph.NodeTestFile:
		return allowTestFiles
	case graph.NodeDependency:
		return n.Properties["kind"] == "api_call"
	}
	return false
}
