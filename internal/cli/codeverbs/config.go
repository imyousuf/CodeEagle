package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/imyousuf/CodeEagle/internal/answer"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/python"
	"github.com/imyousuf/CodeEagle/internal/parser/terraform"
	"github.com/imyousuf/CodeEagle/internal/parser/typescript"
	yamlparse "github.com/imyousuf/CodeEagle/internal/parser/yaml"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/spf13/cobra"
)

// ConfigRequest is the config verb. Text lists definitions, reads and
// literal defaults. json keeps the same object the handler returns.
type ConfigRequest struct {
	Target string   `json:"target,omitempty"`
	Names  []string `json:"names,omitempty"`
	In     string   `json:"in,omitempty"`
	JSON   bool     `json:"json,omitempty"`
	Fresh  bool     `json:"fresh,omitempty"`
	Budget int      `json:"budget,omitempty"`
	Limit  int      `json:"limit,omitempty"`
}

// ConfigHit is one env definition or read. Node IDs stay out of the payload.
type ConfigHit struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	FilePath string `json:"file_path"`
	Line     int    `json:"line,omitempty"`
	Default  string `json:"default,omitempty"`
	Via      string `json:"via,omitempty"`
	Language string `json:"language,omitempty"`
	Key      string `json:"key,omitempty"`
}

// ConfigEntry is the answer for one key. Files lists every match, including
// hits omitted by limit, so a short page cannot hide a file.
type ConfigEntry struct {
	Target  string      `json:"target"`
	Total   int         `json:"total"`
	Files   []string    `json:"files"`
	Hits    []ConfigHit `json:"hits"`
	Omitted int         `json:"omitted,omitempty"`
}

// ConfigResult is the structured payload. Stamp fills the snapshot fields.
type ConfigResult struct {
	Method            string        `json:"method"`
	Roots             []string      `json:"roots,omitempty"`
	View              string        `json:"view"`
	Generation        uint64        `json:"generation"`
	PendingEmbeddings int           `json:"pending_embeddings"`
	Entries           []ConfigEntry `json:"entries"`
}

func init() {
	Register(Verb{
		Name:   "config",
		Op:     "config",
		CLI:    configCommand,
		MCP:    configTool{},
		Handle: handleConfig,
	})
}

func callConfig(ctx context.Context, r ConfigRequest) (json.RawMessage, error) {
	d, ok := ctx.Value(dispatchKey{}).(Dispatch)
	if !ok {
		return nil, fmt.Errorf("code verb dispatcher unavailable")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return d(ctx, "config", b)
}

func configCommand() *cobra.Command {
	var r ConfigRequest
	cmd := &cobra.Command{
		Use:   "config <key>...",
		Short: "Definitions, reads and defaults for an environment key",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r.Names = args
			data, err := callConfig(cmd.Context(), r)
			if err != nil {
				return err
			}
			return renderConfig(cmd.OutOrStdout(), data, r)
		},
	}
	cmd.Flags().BoolVar(&r.JSON, "json", false, "print structured JSON")
	cmd.Flags().BoolVar(&r.Fresh, "fresh", false, "index latest changes before answering")
	cmd.Flags().IntVar(&r.Budget, "budget", answer.DefaultBudget, "maximum characters of text output")
	cmd.Flags().IntVar(&r.Limit, "limit", 100, "maximum hits per key (up to 1000)")
	cmd.Flags().StringVar(&r.In, "in", "", "restrict hits to a repository-relative file or directory")
	return cmd
}

type configTool struct{}

func (configTool) Name() string { return "config" }

func (configTool) Description() string {
	return "Definitions, reads and literal defaults for an environment key across Go, Python, TypeScript, compose, Kubernetes, Helm, Terraform and workflow env. Fuzzy token match: config customer_id finds CUSTOMER_ID. Returns compact text; json=true returns structured data."
}

func (configTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target": map[string]any{"type": "string", "description": "Environment key, fuzzy (customer_id matches CUSTOMER_ID)"},
			"names":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"in":     map[string]any{"type": "string"},
			"json":   map[string]any{"type": "boolean"},
			"fresh":  map[string]any{"type": "boolean"},
			"budget": map[string]any{"type": "integer", "minimum": 0},
			"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 1000},
		},
		"anyOf": []any{
			map[string]any{"required": []string{"target"}},
			map[string]any{"required": []string{"names"}},
		},
	}
}

func (configTool) Execute(ctx context.Context, args map[string]any) (string, bool) {
	b, err := json.Marshal(args)
	if err != nil {
		return err.Error(), false
	}
	var r ConfigRequest
	if err := json.Unmarshal(b, &r); err != nil {
		return err.Error(), false
	}
	data, err := callConfig(ctx, r)
	if err != nil {
		return err.Error(), false
	}
	var out bytes.Buffer
	if err := renderConfig(&out, data, r); err != nil {
		return err.Error(), false
	}
	return out.String(), true
}

func handleConfig(ctx context.Context, s graph.Store, payload json.RawMessage) (json.RawMessage, error) {
	r, err := decodeConfig(payload)
	if err != nil {
		return nil, err
	}
	view, _ := ctx.Value(viewKey{}).(View)
	hits, err := collectConfig(ctx, s, view)
	if err != nil {
		return nil, err
	}
	result := ConfigResult{Method: "config", Roots: view.Roots, Entries: []ConfigEntry{}}
	for _, name := range r.Names {
		result.Entries = append(result.Entries, configEntry(name, hits, r))
	}
	return json.Marshal(result)
}

func decodeConfig(b json.RawMessage) (ConfigRequest, error) {
	var r ConfigRequest
	if len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, &r); err != nil {
			return r, err
		}
	}
	r.Names = answer.SplitNames(append(append([]string{}, r.Names...), r.Target))
	if len(r.Names) == 0 {
		return r, fmt.Errorf("target is required")
	}
	if r.Limit == 0 {
		r.Limit = 100
	}
	if r.Limit < 1 || r.Limit > 1000 {
		return r, fmt.Errorf("limit must be 1..1000")
	}
	if r.Budget < 0 {
		return r, fmt.Errorf("budget cannot be negative")
	}
	if r.Budget == 0 {
		r.Budget = answer.DefaultBudget
	}
	return r, nil
}

func configEntry(name string, hits []ConfigHit, r ConfigRequest) ConfigEntry {
	var matched []ConfigHit
	for _, h := range hits {
		if r.In != "" && !underPath(h.FilePath, r.In) {
			continue
		}
		if envMatch(name, h.Name, h.Key) {
			matched = append(matched, h)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		a, b := matched[i], matched[j]
		if kindRank(a.Kind) != kindRank(b.Kind) {
			return kindRank(a.Kind) < kindRank(b.Kind)
		}
		if sa, sb := matchScore(name, a), matchScore(name, b); sa != sb {
			return sa < sb
		}
		if serviceKey(a.FilePath) != serviceKey(b.FilePath) {
			return serviceKey(a.FilePath) < serviceKey(b.FilePath)
		}
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Via < b.Via
	})
	seen := map[string]bool{}
	var files []string
	for _, h := range matched {
		if h.FilePath != "" && !seen[h.FilePath] {
			seen[h.FilePath] = true
			files = append(files, h.FilePath)
		}
	}
	entry := ConfigEntry{Target: name, Total: len(matched), Files: files, Hits: matched}
	if len(matched) > r.Limit {
		entry.Omitted = len(matched) - r.Limit
		entry.Hits = matched[:r.Limit]
	}
	return entry
}

func collectConfig(ctx context.Context, s graph.Store, view View) ([]ConfigHit, error) {
	var hits []ConfigHit
	if s != nil {
		for _, kind := range []string{"env_def", "env_read"} {
			nodes, err := s.QueryNodes(ctx, graph.NodeFilter{Properties: map[string]string{"kind": kind}})
			if err != nil {
				return nil, err
			}
			for _, n := range nodes {
				if h, ok := hitFromNode(n, view.Roots); ok {
					hits = append(hits, h)
				}
			}
		}
	}
	scanned, err := scanRoots(ctx, view.Roots, view.Branch)
	if err != nil {
		return nil, err
	}
	return dedupeConfigHits(append(hits, scanned...)), nil
}

func scanRoots(ctx context.Context, roots []string, branch string) ([]ConfigHit, error) {
	var hits []ConfigHit
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			continue
		}
		var files []sourced
		if branch != "" {
			files, err = gitFiles(ctx, root, branch)
		} else {
			files, err = diskFiles(ctx, root)
		}
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			for _, n := range extractRel(f.rel, f.content) {
				if h, ok := hitFromNode(n, nil); ok {
					hits = append(hits, h)
				}
			}
		}
	}
	return hits, nil
}

type sourced struct {
	rel     string
	content []byte
}

func diskFiles(ctx context.Context, root string) ([]sourced, error) {
	var out []sourced
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && skipConfigDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if !interestingEnv(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 1<<20 {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil || !textFile(content) {
			return nil
		}
		out = append(out, sourced{rel: rel, content: content})
		return nil
	})
	return out, err
}

func gitFiles(ctx context.Context, root, branch string) ([]sourced, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", root, "ls-tree", "-r", "--name-only", branch).Output()
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", branch, err)
	}
	var files []sourced
	for _, rel := range strings.Split(string(out), "\n") {
		rel = filepath.ToSlash(strings.TrimSpace(rel))
		if rel == "" || !interestingEnv(rel) {
			continue
		}
		content, err := exec.CommandContext(ctx, "git", "-C", root, "show", branch+":"+rel).Output()
		if err != nil || !textFile(content) || len(content) > 1<<20 {
			continue
		}
		files = append(files, sourced{rel: rel, content: content})
	}
	return files, nil
}

func skipConfigDir(name string) bool {
	switch name {
	case ".git", ".hg", ".svn", "node_modules", "vendor", "dist", "build", ".CodeEagle", "__pycache__", ".venv", "venv":
		return true
	default:
		return false
	}
}

func interestingEnv(rel string) bool {
	base := strings.ToLower(filepath.Base(rel))
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") {
		return true
	}
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go", ".py", ".pyi", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".yml", ".yaml", ".tf", ".tfvars", ".hcl":
		return true
	default:
		return false
	}
}

func extractRel(rel string, content []byte) []*graph.Node {
	base := strings.ToLower(filepath.Base(rel))
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") {
		return yamlparse.ExtractDotEnv(rel, content)
	}
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go":
		return golang.Extract(rel, content)
	case ".py", ".pyi":
		return python.Extract(rel, content)
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return typescript.Extract(rel, content)
	case ".yml", ".yaml":
		return yamlparse.Extract(rel, content)
	case ".tf", ".tfvars", ".hcl":
		return terraform.Extract(rel, content)
	default:
		return nil
	}
}

func textFile(b []byte) bool {
	n := len(b)
	if n > 8000 {
		n = 8000
	}
	return !bytes.Contains(b[:n], []byte{0})
}

func hitFromNode(n *graph.Node, roots []string) (ConfigHit, bool) {
	if n == nil || n.Properties == nil {
		return ConfigHit{}, false
	}
	kind := n.Properties["kind"]
	if kind != "env_read" && kind != "env_def" {
		return ConfigHit{}, false
	}
	if strings.TrimSpace(n.Name) == "" {
		return ConfigHit{}, false
	}
	return ConfigHit{
		Kind:     kind,
		Name:     n.Name,
		FilePath: displayPath(n.FilePath, roots),
		Line:     n.Line,
		Default:  n.Properties["default"],
		Via:      n.Properties["via"],
		Language: n.Language,
		Key:      n.Properties["key"],
	}, true
}

func displayPath(path string, roots []string) string {
	path = filepath.Clean(path)
	if filepath.IsAbs(path) {
		if rel := search.RelativePath(path, roots); rel != "" {
			path = rel
		}
	}
	return filepath.ToSlash(path)
}

func dedupeConfigHits(hits []ConfigHit) []ConfigHit {
	seen := map[string]bool{}
	var out []ConfigHit
	for _, h := range hits {
		k := h.Kind + "\x00" + h.Name + "\x00" + h.FilePath + "\x00" + fmt.Sprintf("%d", h.Line) + "\x00" + h.Via
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, h)
	}
	return out
}

func kindRank(kind string) int {
	if kind == "env_def" {
		return 0
	}
	return 1
}

func serviceKey(path string) string {
	path = filepath.ToSlash(path)
	if i := strings.Index(path, "/"); i >= 0 {
		return path[:i]
	}
	return path
}

func underPath(path, dir string) bool {
	path = filepath.ToSlash(filepath.Clean(path))
	dir = filepath.ToSlash(filepath.Clean(dir))
	return dir == "." || dir == "" || path == dir || strings.HasPrefix(path, dir+"/")
}

func envMatch(query string, fields ...string) bool {
	qn := normToken(query)
	if qn == "" {
		return false
	}
	qt := tokens(query)
	for _, f := range fields {
		if f == "" {
			continue
		}
		fn := normToken(f)
		if fn == qn || (len(qn) >= 3 && strings.Contains(fn, qn)) {
			return true
		}
		if tokenSubset(qt, tokens(f)) {
			return true
		}
	}
	return false
}

func matchScore(query string, h ConfigHit) int {
	qn := normToken(query)
	for _, f := range []string{h.Name, h.Key} {
		if f != "" && normToken(f) == qn {
			return 0
		}
	}
	for _, f := range []string{h.Name, h.Key} {
		if f != "" && qn != "" && strings.Contains(normToken(f), qn) {
			return 1
		}
	}
	return 2
}

func tokens(s string) []string {
	var parts []string
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			parts = append(parts, b.String())
			b.Reset()
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) && b.Len() > 0 {
			prev := rs[i-1]
			if unicode.IsLower(prev) || unicode.IsDigit(prev) {
				flush()
			}
		}
		b.WriteRune(unicode.ToLower(r))
	}
	flush()
	return parts
}

func normToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func tokenSubset(query, name []string) bool {
	if len(query) == 0 {
		return false
	}
	have := map[string]bool{}
	for _, t := range name {
		have[t] = true
	}
	for _, t := range query {
		if !have[t] {
			return false
		}
	}
	return true
}

func renderConfig(w io.Writer, payload json.RawMessage, r ConfigRequest) error {
	if r.JSON {
		var value any
		if err := json.Unmarshal(payload, &value); err != nil {
			return err
		}
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		return enc.Encode(value)
	}
	var result ConfigResult
	if err := json.Unmarshal(payload, &result); err != nil {
		return err
	}
	budget := r.Budget
	if budget <= 0 {
		budget = answer.DefaultBudget
	}
	if len(result.Entries) == 0 {
		_, err := fmt.Fprintln(w, "config: 0 hits in 0 files")
		return err
	}
	remain := budget
	for i, entry := range result.Entries {
		if i > 0 {
			if _, err := io.WriteString(w, "\n"); err != nil {
				return err
			}
			remain--
			if remain < 0 {
				remain = 0
			}
		}
		text := renderEntry(entry, remain)
		if _, err := io.WriteString(w, text); err != nil {
			return err
		}
		remain -= utf8.RuneCountInString(text)
		if remain < 0 {
			remain = 0
		}
	}
	return nil
}

func renderEntry(entry ConfigEntry, budget int) string {
	header := fmt.Sprintf("config %s: %d hits in %d files\n", entry.Target, entry.Total, len(entry.Files))
	if entry.Total == 0 {
		return header + "no definitions or reads\n"
	}
	var b strings.Builder
	b.WriteString(header)
	section := ""
	shown := map[string]bool{}
	shownHits := 0
	for _, h := range entry.Hits {
		kind := "reads:"
		if h.Kind == "env_def" {
			kind = "definitions:"
		}
		block := ""
		if kind != section {
			block = kind + "\n"
		}
		line := formatHit(h) + "\n"
		next := utf8.RuneCountInString(b.String()) + utf8.RuneCountInString(block) + utf8.RuneCountInString(line)
		if shownHits > 0 && next > budget {
			break
		}
		if block != "" {
			b.WriteString(block)
			section = kind
		}
		b.WriteString(line)
		shown[h.FilePath] = true
		shownHits++
		if utf8.RuneCountInString(b.String()) > budget {
			break
		}
	}
	var missing []string
	seen := map[string]bool{}
	for _, f := range entry.Files {
		if f == "" || shown[f] || seen[f] {
			continue
		}
		seen[f] = true
		missing = append(missing, f)
	}
	hidden := entry.Total - shownHits
	if hidden > 0 {
		fmt.Fprintf(&b, "+%d more: --limit 50 or --budget 8000", hidden)
		if len(missing) > 0 {
			b.WriteByte(' ')
			b.WriteString(strings.Join(missing, " "))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func formatHit(h ConfigHit) string {
	var text strings.Builder
	fmt.Fprintf(&text, "%s:%d  %s", h.FilePath, h.Line, h.Name)
	if h.Via != "" {
		text.WriteString("  ")
		text.WriteString(h.Via)
	}
	if h.Default != "" {
		d := strings.ReplaceAll(h.Default, "\n", " ")
		if utf8.RuneCountInString(d) > 100 {
			d = string([]rune(d)[:100])
		}
		text.WriteString("  default=")
		text.WriteString(d)
	}
	return text.String()
}
