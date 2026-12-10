package retrieval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/imyousuf/CodeEagle/tools/agenteval/schema"
)

var backticks = regexp.MustCompile("`([^`]+)`")
var ident = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9.]*$`)
var screaming = regexp.MustCompile(`\b[A-Z][A-Z_0-9]*_[A-Z_0-9]+\b`)
var dirs = regexp.MustCompile(`\b(?:[A-Za-z_][A-Za-z_0-9.-]*/)+[A-Za-z_0-9.-]*`)

func Identifiers(q schema.Question) []string {
	var out []string
	for _, m := range backticks.FindAllStringSubmatch(q.Question, -1) {
		if ident.MatchString(m[1]) {
			out = append(out, m[1])
		}
	}
	return distinct(append(out, screaming.FindAllString(q.Question, -1)...))
}
func Probes(q schema.Question) []schema.Probe {
	out := []schema.Probe{{Verb: "where", Query: q.Question}}
	cat := strings.ToLower(q.Category + " " + q.Question)
	for _, x := range Identifiers(q) {
		out = append(out, schema.Probe{Verb: "def", Query: x})
		for _, r := range []struct {
			words []string
			verb  string
		}{{[]string{"caller", "impact"}, "callers"}, {[]string{"implementor", "implements", "implementation"}, "impls"}, {[]string{"test"}, "tests"}} {
			for _, w := range r.words {
				if strings.Contains(cat, w) {
					out = append(out, schema.Probe{Verb: r.verb, Query: x})
					break
				}
			}
		}
	}
	for _, d := range dirs.FindAllString(q.Question, -1) {
		out = append(out, schema.Probe{Verb: "pkg", Query: strings.TrimSuffix(d, "/")})
	}
	for _, x := range screaming.FindAllString(q.Question, -1) {
		out = append(out, schema.Probe{Verb: "config", Query: x})
	}
	out = append(out, q.Probes...)
	seen := map[string]bool{}
	var res []schema.Probe
	for _, p := range out {
		k := p.Verb + "\x00" + p.Query
		if !seen[k] {
			seen[k] = true
			res = append(res, p)
		}
	}
	return res
}
func distinct(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

type Metrics struct {
	Files        []string `json:"files"`
	Recall5      float64  `json:"recall_at_5"`
	Recall10     float64  `json:"recall_at_10"`
	Recall20     float64  `json:"recall_at_20"`
	SymbolRecall float64  `json:"symbol_recall"`
	Chars        int      `json:"output_chars"`
	LatencyMS    float64  `json:"latency_ms"`
	Error        string   `json:"error,omitempty"`
}

func recall(gold, got []string, k int) float64 {
	gold = distinct(gold)
	if len(gold) == 0 {
		return 1
	}
	hits := 0
	for _, g := range gold {
		for i, x := range got {
			if i >= k {
				break
			}
			if x == g {
				hits++
				break
			}
		}
	}
	return float64(hits) / float64(len(gold))
}
func Score(q schema.Question, files []string, output string) Metrics {
	files = distinct(files)
	var syms []string
	for _, s := range q.Gold.Symbols {
		re := regexp.MustCompile(`\b` + regexp.QuoteMeta(s) + `\b`)
		if re.MatchString(output) {
			syms = append(syms, s)
		}
	}
	return Metrics{Files: files, Recall5: recall(q.Gold.Files, files, 5), Recall10: recall(q.Gold.Files, files, 10), Recall20: recall(q.Gold.Files, files, 20), SymbolRecall: recall(q.Gold.Symbols, syms, len(syms)), Chars: utf8.RuneCountInString(output)}
}

type Record struct {
	ID        string        `json:"id"`
	Category  string        `json:"category"`
	Kind      string        `json:"kind"` // probe or question (union)
	Probe     *schema.Probe `json:"probe,omitempty"`
	Skipped   bool          `json:"skipped,omitempty"`
	CodeEagle Metrics       `json:"codeeagle"`
	Grep      Metrics       `json:"grep"`
	Output    string        `json:"output,omitempty"`
}
type Options struct {
	Repo, Binary, Home, Config, DB, Out string
	Timeout                             time.Duration
	Execute                             func(binary string, args []string) (string, float64, error)
}

func Command(o Options, args ...string) (string, float64, error) {
	if o.Execute != nil {
		return o.Execute(o.Binary, args)
	}
	ctx, cancel := context.WithTimeout(context.Background(), o.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, o.Binary, args...)
	cmd.Dir = o.Repo
	cmd.Env = os.Environ()
	if o.Home != "" {
		cmd.Env = append(cmd.Env, "HOME="+o.Home)
	}
	// Answers are read from stdout alone. A library linked into the binary may
	// warn on stderr (poppler builds do on some CPUs), which would otherwise
	// corrupt the JSON the harness decodes; stderr is kept for failures.
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	e := cmd.Run()
	ms := float64(time.Since(start).Microseconds()) / 1000
	if e != nil {
		return stdout.String() + stderr.String(), ms, e
	}
	return stdout.String(), ms, nil
}

// Args prepends the shared config flags. Symbol verbs also get --json, because
// text is their default and prepare plus the callers gate still decode JSON.
// TextArgs is the same command without --json: the characters an agent sees.
func (o Options) Args(args ...string) []string {
	return o.assemble(args, true)
}
func (o Options) TextArgs(args ...string) []string {
	return o.assemble(args, false)
}
func (o Options) assemble(args []string, jsonSymbol bool) []string {
	var a []string
	if o.Config != "" {
		a = append(a, "--config", o.Config)
	}
	if o.DB != "" {
		a = append(a, "--db-path", o.DB)
	}
	if jsonSymbol {
		args = jsonSymbolArgs(args)
	}
	return append(a, args...)
}
func symbolVerb(verb string) bool {
	switch verb {
	case "find_symbol", "refs", "callers", "impls":
		return true
	default:
		return false
	}
}
func jsonSymbolArgs(args []string) []string {
	if len(args) == 0 || !symbolVerb(args[0]) {
		return args
	}
	for _, a := range args[1:] {
		if a == "--json" {
			return args
		}
	}
	out := make([]string, 0, len(args)+1)
	out = append(out, args[0], "--json")
	return append(out, args[1:]...)
}

// Paths preserves output order, including JSON string values, and accepts only
// tracked repository files. Absolute index paths are normalized to the copy.
func Paths(output, repo string, tracked []string) []string {
	type hit struct {
		file string
		pos  int
	}
	var hits []hit
	for _, f := range tracked {
		for _, candidate := range []string{f, filepath.ToSlash(filepath.Join(repo, f))} {
			start := 0
			for start < len(output) {
				i := strings.Index(output[start:], candidate)
				if i < 0 {
					break
				}
				i += start
				end := i + len(candidate)
				before := i == 0 || strings.ContainsRune("\"' \t\n(", rune(output[i-1]))
				after := end == len(output) || strings.ContainsRune("\"': \t\n,})", rune(output[end]))
				if before && after {
					hits = append(hits, hit{f, i})
					break
				}
				start = end
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].pos == hits[j].pos {
			return hits[i].file < hits[j].file
		}
		return hits[i].pos < hits[j].pos
	})
	var out []string
	for _, h := range hits {
		out = append(out, h.file)
	}
	return distinct(out)
}
func grep(o Options, q schema.Question, ids []string) (Metrics, string) {
	counts := map[string]int{}
	var output strings.Builder
	var elapsed float64
	var errors []string
	for _, x := range ids {
		goopt := o
		goopt.Binary = "git"
		s, t, e := Command(goopt, "grep", "-n", "-w", "-F", "-e", x, "--")
		elapsed += t
		if e != nil {
			if exit, ok := e.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				errors = append(errors, e.Error())
			}
		}
		output.WriteString(s)
		for _, l := range strings.Split(s, "\n") {
			if f, _, ok := strings.Cut(l, ":"); ok {
				counts[f]++
			}
		}
	}
	var files []string
	for f := range counts {
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool {
		if counts[files[i]] == counts[files[j]] {
			return files[i] < files[j]
		}
		return counts[files[i]] > counts[files[j]]
	})
	m := Score(q, files, output.String())
	m.LatencyMS = elapsed
	m.Error = strings.Join(errors, "; ")
	return m, output.String()
}
func Run(o Options, qs []schema.Question) ([]Record, error) {
	goopt := o
	goopt.Binary = "git"
	s, _, e := Command(goopt, "ls-files")
	if e != nil {
		return nil, e
	}
	tracked := strings.Fields(s)
	help, _, e := Command(o, "--help")
	if e != nil {
		return nil, fmt.Errorf("binary help: %w: %s", e, help)
	}
	supported := map[string]bool{}
	for _, l := range strings.Split(help, "\n") {
		f := strings.Fields(l)
		if len(f) > 0 {
			supported[f[0]] = true
		}
	}
	var records []Record
	for _, q := range qs {
		var allFiles []string
		var allShown strings.Builder
		var elapsed float64
		var errs []string
		for _, p := range Probes(q) {
			p := p
			r := Record{ID: q.ID, Category: q.Category, Kind: "probe", Probe: &p}
			if !supported[p.Verb] {
				r.Skipped = true
			} else {
				// Symbol verbs run twice: --json (kept in Output for inspection and
				// for callers that decode it) and the default text, which is what an
				// agent receives. Recall, ranking and chars are all scored on the
				// text, so a compact renderer that drops or reorders files shows up
				// as lost recall rather than passing by construction.
				s, t, e := Command(o, o.Args(p.Verb, p.Query)...)
				shown, shownT, shownE := s, t, e
				if symbolVerb(p.Verb) {
					shown, shownT, shownE = Command(o, o.TextArgs(p.Verb, p.Query)...)
				}
				r.Output = s
				r.CodeEagle = Score(q, Paths(shown, o.Repo, tracked), shown)
				r.CodeEagle.Chars = utf8.RuneCountInString(shown)
				r.CodeEagle.LatencyMS = shownT
				var probeErr []string
				if e != nil {
					probeErr = append(probeErr, e.Error())
				}
				if symbolVerb(p.Verb) && shownE != nil {
					probeErr = append(probeErr, shownE.Error())
				}
				if len(probeErr) > 0 {
					r.CodeEagle.Error = strings.Join(probeErr, "; ")
					errs = append(errs, r.CodeEagle.Error)
				}
				allShown.WriteString(shown)
				allFiles = append(allFiles, r.CodeEagle.Files...)
				elapsed += shownT
			}
			if p.Verb != "where" && p.Verb != "pkg" {
				r.Grep, _ = grep(o, q, []string{p.Query})
			}
			records = append(records, r)
		}
		ce := Score(q, allFiles, allShown.String())
		ce.Chars = utf8.RuneCountInString(allShown.String())
		ce.LatencyMS = elapsed
		ce.Error = strings.Join(errs, "; ")
		ids := Identifiers(q)
		for _, p := range q.Probes {
			if ident.MatchString(p.Query) && p.Verb != "where" && p.Verb != "pkg" {
				ids = append(ids, p.Query)
			}
		}
		gm, _ := grep(o, q, distinct(ids))
		records = append(records, Record{ID: q.ID, Category: q.Category, Kind: "question", CodeEagle: ce, Grep: gm})
	}
	if e := os.MkdirAll(o.Out, 0755); e != nil {
		return nil, e
	}
	f, e := os.Create(filepath.Join(o.Out, "retrieval.jsonl"))
	if e != nil {
		return nil, e
	}
	enc := json.NewEncoder(f)
	for _, r := range records {
		if e = enc.Encode(r); e != nil {
			f.Close()
			return nil, e
		}
	}
	if e = f.Close(); e != nil {
		return nil, e
	}
	return records, Report(o.Out, records)
}
func Report(out string, records []Record) error {
	type agg struct {
		n, skipped, probes int
		c, g               Metrics
	}
	cats := map[string]*agg{}
	for _, r := range records {
		a := cats[r.Category]
		if a == nil {
			a = &agg{}
			cats[r.Category] = a
		}
		if r.Kind == "probe" {
			a.probes++
			if r.Skipped {
				a.skipped++
			}
			continue
		}
		a.n++
		a.c.Recall5 += r.CodeEagle.Recall5
		a.c.Recall10 += r.CodeEagle.Recall10
		a.c.Recall20 += r.CodeEagle.Recall20
		a.c.Chars += r.CodeEagle.Chars
		a.g.Recall5 += r.Grep.Recall5
		a.g.Recall10 += r.Grep.Recall10
		a.g.Recall20 += r.Grep.Recall20
		a.g.Chars += r.Grep.Chars
	}
	var b strings.Builder
	b.WriteString("| Category | Questions | CE R@5/10/20 | grep R@5/10/20 | CE chars | grep chars | Skipped probes |\n|---|---:|---|---|---:|---:|---:|\n")
	var keys []string
	for k := range cats {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a := cats[k]
		n := float64(a.n)
		if n == 0 {
			n = 1
		}
		fmt.Fprintf(&b, "| %s | %d | %.3f/%.3f/%.3f | %.3f/%.3f/%.3f | %d | %d | %d/%d |\n", k, a.n, a.c.Recall5/n, a.c.Recall10/n, a.c.Recall20/n, a.g.Recall5/n, a.g.Recall10/n, a.g.Recall20/n, a.c.Chars, a.g.Chars, a.skipped, a.probes)
	}
	return os.WriteFile(filepath.Join(out, "retrieval.md"), []byte(b.String()), 0644)
}
