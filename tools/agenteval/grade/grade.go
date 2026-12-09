// Package grade scores saved answers against blinded evidence-backed rubrics.
package grade

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/imyousuf/CodeEagle/tools/agenteval/agent"
)

type ItemScore struct {
	Score  float64 `json:"score"`
	Reason string  `json:"reason"`
}
type Judgment struct {
	Items []ItemScore `json:"items"`
}
type Result struct {
	Record                agent.Record `json:"record"`
	Items                 []ItemScore  `json:"items"`
	Score                 float64      `json:"score"`
	Answered              bool         `json:"answered"`
	RequiredFileRecall    float64      `json:"required_file_recall"`
	HallucinatedCitations []string     `json:"hallucinated_citations"`
	JudgeCost             float64      `json:"judge_cost_usd"`
	JudgeUsage            agent.Usage  `json:"judge_usage"`
	Error                 string       `json:"error,omitempty"`
}

var (
	markdownLinkRE = regexp.MustCompile(`\[([^\]]*)\]\(([^)\s]+)\)`)
	nonFileURLRE   = regexp.MustCompile(`(?i)\b(?:https?|wss?|ftp|ssh|git|postgres(?:ql)?|mysql|redis|grpc|mailto)://\S+|\bmailto:\S+`)
	colonCiteRE    = regexp.MustCompile(`([A-Za-z0-9_./@+\[\]-]+):([0-9]+)(?:-([0-9]+)|:([0-9]+))?`)
	anchorCiteRE   = regexp.MustCompile(`([A-Za-z0-9_./@+\[\]-]+)#L([0-9]+)(?:-L?([0-9]+))?`)
	backtickRE     = regexp.MustCompile("`([^`\\s]+)`")
)

var knownFileExts = map[string]bool{
	".go": true, ".py": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true,
	".mjs": true, ".cjs": true, ".yaml": true, ".yml": true, ".json": true, ".jsonl": true,
	".md": true, ".markdown": true, ".toml": true, ".sql": true, ".sh": true, ".bash": true,
	".zsh": true, ".proto": true, ".mod": true, ".sum": true, ".work": true, ".txt": true,
	".cfg": true, ".conf": true, ".ini": true, ".env": true, ".html": true, ".htm": true,
	".css": true, ".scss": true, ".sass": true, ".less": true, ".xml": true, ".csv": true,
	".tsv": true, ".tf": true, ".tfvars": true, ".hcl": true, ".rs": true, ".java": true,
	".kt": true, ".kts": true, ".scala": true, ".c": true, ".h": true, ".cpp": true,
	".cc": true, ".cxx": true, ".hpp": true, ".hh": true, ".cs": true, ".rb": true,
	".php": true, ".swift": true, ".vue": true, ".svelte": true, ".astro": true,
	".graphql": true, ".gql": true, ".prisma": true, ".mk": true, ".lock": true,
	".dockerfile": true, ".gitignore": true, ".gitattributes": true, ".editorconfig": true,
	".npmrc": true, ".nvmrc": true, ".tmpl": true, ".tpl": true, ".gotmpl": true,
	".golden": true, ".snap": true, ".patch": true, ".diff": true, ".log": true,
	".svg": true, ".png": true, ".jpg": true, ".jpeg": true, ".pdf": true, ".docx": true,
	".vtt": true, ".srt": true,
}

var knownExtensionlessFiles = map[string]bool{
	"Makefile": true, "Dockerfile": true, "Procfile": true, "Justfile": true,
	"Jenkinsfile": true, "Vagrantfile": true, "Gemfile": true, "Rakefile": true,
	"Brewfile": true, "Taskfile": true, "Caddyfile": true, "Containerfile": true,
	"LICENSE": true, "README": true, "CHANGELOG": true, "OWNERS": true, "CODEOWNERS": true,
}

var importPathPrefixes = []string{
	"github.com/", "golang.org/", "gopkg.in/", "google.golang.org/", "k8s.io/", "sigs.k8s.io/",
}

func safeFile(repo, path string) (string, error) {
	if filepath.IsAbs(path) {
		return "", fmt.Errorf("absolute evidence path")
	}
	return resolveInRepo(repo, path, false)
}

func resolveInRepo(repo, path string, allowAbs bool) (string, error) {
	base, e := filepath.EvalSymlinks(repo)
	if e != nil {
		return "", e
	}
	var candidate string
	if filepath.IsAbs(path) {
		if !allowAbs {
			return "", fmt.Errorf("absolute evidence path")
		}
		candidate = filepath.Clean(path)
	} else {
		candidate = filepath.Join(base, filepath.FromSlash(path))
	}
	full, e := filepath.EvalSymlinks(candidate)
	if e != nil {
		return "", e
	}
	rel, e := filepath.Rel(base, full)
	if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("evidence escapes repository")
	}
	info, e := os.Stat(full)
	if e != nil {
		return "", e
	}
	if info.IsDir() {
		return "", fmt.Errorf("path is a directory")
	}
	return full, nil
}

func readLines(repo, path string) ([]string, error) {
	p, e := safeFile(repo, path)
	if e != nil {
		return nil, e
	}
	return readFileLines(p)
}

func readFileLines(p string) ([]string, error) {
	b, e := os.ReadFile(p)
	if e != nil {
		return nil, e
	}
	if len(b) == 0 {
		return []string{}, nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"), nil
}

func Recall(required, got []string) float64 {
	want := map[string]bool{}
	have := map[string]bool{}
	for _, s := range required {
		want[strings.TrimPrefix(s, "./")] = true
	}
	for _, s := range got {
		have[strings.TrimPrefix(s, "./")] = true
	}
	if len(want) == 0 {
		return 1
	}
	n := 0
	for s := range want {
		if have[s] {
			n++
		}
	}
	return float64(n) / float64(len(want))
}

func stripFencedCodeBlocks(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	var fence string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if fence == "" {
			if strings.HasPrefix(trimmed, "```") {
				fence = "```"
				out = append(out, "")
				continue
			}
			if strings.HasPrefix(trimmed, "~~~") {
				fence = "~~~"
				out = append(out, "")
				continue
			}
			out = append(out, line)
		} else {
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
			out = append(out, "")
		}
	}
	return strings.Join(out, "\n")
}

func trimUnbalancedBracket(p string) string {
	for strings.Count(p, "[") > strings.Count(p, "]") {
		idx := strings.LastIndex(p, "[")
		if idx < 0 {
			break
		}
		p = p[idx+1:]
	}
	return p
}

func allNumericSegments(p string) bool {
	if p == "" {
		return true
	}
	hasDigit := false
	for _, r := range p {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r == '.' || r == '/' || r == '-' || r == 'T' || r == 'Z':
		default:
			return false
		}
	}
	return hasDigit
}

func hasKnownFileName(p string) bool {
	base := filepath.Base(filepath.FromSlash(p))
	if knownExtensionlessFiles[base] {
		return true
	}
	ext := strings.ToLower(filepath.Ext(base))
	if ext != "" && knownFileExts[ext] {
		return true
	}
	return false
}

func isPlausibleFilePath(p string, hasLine bool) bool {
	p = strings.TrimSpace(p)
	if p == "" || strings.Contains(p, "://") || allNumericSegments(p) {
		return false
	}
	if strings.ContainsAny(p, "*?<>\"'{}$") {
		return false
	}
	for _, pref := range importPathPrefixes {
		if strings.HasPrefix(p, pref) && !hasKnownFileName(p) {
			return false
		}
	}
	hasSlash := strings.Contains(p, "/")
	if !hasLine {
		// Bare backticked paths without a line number require a directory separator
		// and a known file name/extension so prose mentions like `sync.go`,
		// directories like `internal/cli`, or routes like `/api/v1/users` are not
		// miscounted as missing files.
		return hasSlash && hasKnownFileName(p)
	}
	return hasKnownFileName(p)
}

// trackedFiles caches git ls-files per repository copy.
var (
	trackedMu    sync.Mutex
	trackedCache = map[string][]string{}
)

// suffixMatches returns absolute paths of tracked files whose repository path
// is path or ends with "/"+path. Absolute or parent-relative paths never match.
func suffixMatches(repo, path string) []string {
	path = strings.TrimPrefix(filepath.ToSlash(path), "./")
	if path == "" || filepath.IsAbs(path) || strings.HasPrefix(path, "../") {
		return nil
	}
	trackedMu.Lock()
	files, ok := trackedCache[repo]
	if !ok {
		out, err := exec.Command("git", "-C", repo, "ls-files", "-z").Output()
		if err == nil {
			for _, f := range strings.Split(string(out), "\x00") {
				if f != "" {
					files = append(files, f)
				}
			}
		}
		trackedCache[repo] = files
	}
	trackedMu.Unlock()
	var out []string
	for _, f := range files {
		if f == path || strings.HasSuffix(f, "/"+path) {
			out = append(out, filepath.Join(repo, f))
		}
	}
	return out
}

func InvalidCitations(repo, answer string) []string {
	var bad []string
	seen := map[string]bool{}
	lineCache := map[string][]string{}
	recordBad := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw != "" && !seen[raw] {
			seen[raw] = true
			bad = append(bad, raw)
		}
	}
	check := func(raw, path string, hasLine bool, start, end int) {
		path = strings.TrimPrefix(path, "file://")
		path = trimUnbalancedBracket(path)
		if path == "" {
			return
		}
		resolved, err := resolveInRepo(repo, path, true)
		if err != nil {
			// Agents often cite a bare file name ("jev.go:76") or a path
			// relative to a package directory. Accept it when a tracked file
			// ends with that path and contains the cited lines.
			if candidates := suffixMatches(repo, path); len(candidates) > 0 {
				for _, c := range candidates {
					if !hasLine {
						return
					}
					if lines, rerr := readFileLines(c); rerr == nil && start >= 1 && end >= start && end <= len(lines) {
						return
					}
				}
				recordBad(raw)
				return
			}
			if isPlausibleFilePath(path, hasLine) {
				recordBad(raw)
			}
			return
		}
		if !hasLine {
			return
		}
		lines, ok := lineCache[resolved]
		if !ok {
			var readErr error
			lines, readErr = readFileLines(resolved)
			if readErr != nil {
				recordBad(raw)
				return
			}
			lineCache[resolved] = lines
		}
		if start < 1 || end < start || end > len(lines) {
			recordBad(raw)
		}
	}

	text := stripFencedCodeBlocks(answer)

	// Pass 1: handle markdown links [label](target) first so link labels like
	// [sync.go:42](internal/cli/sync.go#L42) are validated by their target rather
	// than misread as root-relative paths.
	text = markdownLinkRE.ReplaceAllStringFunc(text, func(match string) string {
		m := markdownLinkRE.FindStringSubmatch(match)
		if len(m) < 3 {
			return match
		}
		target := strings.Trim(strings.TrimSpace(m[2]), "<>")
		if nonFileURLRE.MatchString(target) {
			return " "
		}
		cleanTarget := strings.TrimPrefix(target, "file://")
		if am := anchorCiteRE.FindStringSubmatch(cleanTarget); am != nil && am[0] == cleanTarget {
			start, _ := strconv.Atoi(am[2])
			end := start
			if am[3] != "" {
				end, _ = strconv.Atoi(am[3])
			}
			check(cleanTarget, am[1], true, start, end)
			return " "
		}
		if cm := colonCiteRE.FindStringSubmatch(cleanTarget); cm != nil && cm[0] == cleanTarget {
			start, _ := strconv.Atoi(cm[2])
			end := start
			if cm[3] != "" {
				end, _ = strconv.Atoi(cm[3])
			}
			check(cleanTarget, cm[1], true, start, end)
			return " "
		}
		if strings.HasPrefix(target, "file://") || isPlausibleFilePath(cleanTarget, false) {
			check(cleanTarget, cleanTarget, false, 0, 0)
			return " "
		}
		return " "
	})

	// Pass 2: remove non-file URLs (http://, https://, etc.) and strip file:// scheme.
	text = nonFileURLRE.ReplaceAllString(text, " ")
	text = strings.ReplaceAll(text, "file://", "")

	// Pass 3: path#Lline and path#Lline-Lline / path#Lline-line citations.
	for _, m := range anchorCiteRE.FindAllStringSubmatch(text, -1) {
		path := trimUnbalancedBracket(strings.TrimSpace(m[1]))
		start, _ := strconv.Atoi(m[2])
		end := start
		if m[3] != "" {
			end, _ = strconv.Atoi(m[3])
		}
		raw := m[0]
		if path != m[1] {
			raw = path + strings.TrimPrefix(m[0], m[1])
		}
		check(raw, path, true, start, end)
	}

	// Pass 4: path:line, path:line-line, and path:line:col citations.
	for _, idx := range colonCiteRE.FindAllStringSubmatchIndex(text, -1) {
		if idx[0] > 0 && text[idx[0]-1] == ':' {
			continue
		}
		full := text[idx[0]:idx[1]]
		rawPath := text[idx[2]:idx[3]]
		path := trimUnbalancedBracket(strings.TrimSpace(rawPath))
		start, _ := strconv.Atoi(text[idx[4]:idx[5]])
		end := start
		if idx[6] >= 0 {
			end, _ = strconv.Atoi(text[idx[6]:idx[7]])
		}
		raw := full
		if path != rawPath {
			raw = path + strings.TrimPrefix(full, rawPath)
		}
		check(raw, path, true, start, end)
	}

	// Pass 5: bare backticked repo/absolute file paths without a line anchor.
	for _, m := range backtickRE.FindAllStringSubmatch(text, -1) {
		tok := strings.TrimSpace(m[1])
		if colonCiteRE.MatchString(tok) || anchorCiteRE.MatchString(tok) {
			continue
		}
		check(tok, tok, false, 0, 0)
	}

	return bad
}
func Prompt(fixed string, q agent.Question, r agent.Record) (string, error) {
	if len(q.Gold.Rubric) < 3 || len(q.Gold.Rubric) > 6 {
		return "", fmt.Errorf("question %s needs 3..6 rubric items", q.ID)
	}
	type evidence struct {
		Item     string `json:"item"`
		Location string `json:"evidence"`
		Source   string `json:"source"`
	}
	items := []evidence{}
	for _, it := range q.Gold.Rubric {
		path, line, ok := strings.Cut(it.Evidence, ":")
		n, e := strconv.Atoi(line)
		if !ok || e != nil || n < 1 || it.Text == "" {
			return "", fmt.Errorf("invalid rubric evidence %q", it.Evidence)
		}
		lines, e := readLines(r.Repo, path)
		if e != nil {
			return "", e
		}
		if n > len(lines) {
			return "", fmt.Errorf("evidence beyond EOF: %s", it.Evidence)
		}
		var b strings.Builder
		for i := max(0, n-9); i < min(len(lines), n+8); i++ {
			fmt.Fprintf(&b, "%d: %s\n", i+1, lines[i])
		}
		items = append(items, evidence{it.Text, it.Evidence, b.String()})
	}
	payload := struct {
		Question string            `json:"question"`
		Answer   string            `json:"answer"`
		Items    []evidence        `json:"rubric"`
		Context  map[string]string `json:"context_files"`
	}{Question: q.Question, Answer: r.Answer, Items: items, Context: map[string]string{}}
	for _, path := range q.Gold.ContextFiles {
		lines, e := readLines(r.Repo, path)
		if e != nil {
			return "", e
		}
		text := strings.Join(lines, "\n")
		if len(text) > 256<<10 {
			return "", fmt.Errorf("context file too large: %s", path)
		}
		payload.Context[path] = text
	}
	b, e := json.Marshal(payload)
	if e != nil {
		return "", e
	}
	return fixed + "\n\nEVALUATION DATA (JSON):\n" + string(b), nil
}
func Decode(b []byte, count int) (Judgment, agent.Usage, error) {
	var envelope struct {
		Result     string          `json:"result"`
		Structured json.RawMessage `json:"structured_output"`
		Error      bool            `json:"is_error"`
		Usage      agent.Usage     `json:"usage"`
	}
	var j Judgment
	if e := json.Unmarshal(b, &envelope); e != nil {
		return j, envelope.Usage, e
	}
	if envelope.Error {
		return j, envelope.Usage, fmt.Errorf("judge returned error: %s", envelope.Result)
	}
	payload := []byte(envelope.Result)
	if len(envelope.Structured) > 0 {
		payload = envelope.Structured
	}
	if e := json.Unmarshal(payload, &j); e != nil {
		return j, envelope.Usage, fmt.Errorf("judge structured result: %w", e)
	}
	var required struct {
		Items []struct {
			Score *float64 `json:"score"`
		} `json:"items"`
	}
	if e := json.Unmarshal(payload, &required); e != nil {
		return j, envelope.Usage, e
	}
	for _, it := range required.Items {
		if it.Score == nil {
			return j, envelope.Usage, fmt.Errorf("judge omitted item score")
		}
	}
	if len(j.Items) != count {
		return j, envelope.Usage, fmt.Errorf("judge returned %d items, want %d", len(j.Items), count)
	}
	for _, it := range j.Items {
		if it.Score != 0 && it.Score != 0.5 && it.Score != 1 || strings.TrimSpace(it.Reason) == "" {
			return j, envelope.Usage, fmt.Errorf("invalid item score or missing reason")
		}
	}
	return j, envelope.Usage, nil
}
func JudgeCommand(bin, home, repo, prompt string) agent.Command {
	return agent.Command{Dir: repo, Env: []string{"HOME=" + home, "PATH=/usr/bin:/bin", "LANG=C.UTF-8"}, Args: []string{bin, "-p", prompt, "--safe-mode", "--model", "opus", "--tools", "", "--no-session-persistence", "--output-format", "json", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--json-schema", `{"type":"object","required":["items"],"additionalProperties":false,"properties":{"items":{"type":"array","items":{"type":"object","required":["score","reason"],"additionalProperties":false,"properties":{"score":{"type":"number","enum":[0,0.5,1]},"reason":{"type":"string"}}}}}}`}}
}
func Score(ctx context.Context, q agent.Question, r agent.Record, fixed, bin, home, raw string, pool *agent.Pool) (Result, error) {
	result := Result{Record: r, RequiredFileRecall: Recall(q.Gold.RequiredFiles, r.FilesCited), HallucinatedCitations: InvalidCitations(r.Repo, r.Answer)}
	if r.Error != "" {
		result.Error = "agent failed: " + r.Error
		return result, fmt.Errorf("%s", result.Error)
	}
	prompt, e := Prompt(fixed, q, r)
	if e != nil {
		result.Error = e.Error()
		return result, e
	}
	out, e := pool.Run(ctx, JudgeCommand(bin, home, r.Repo, prompt))
	result.JudgeCost = out.Cost
	if err := os.WriteFile(raw, out.Stdout, 0600); err != nil {
		return result, err
	}
	if err := os.WriteFile(raw+".stderr", out.Stderr, 0600); err != nil {
		return result, err
	}
	if err := agent.SaveAttempts(raw, out.History); err != nil {
		return result, err
	}
	if e != nil {
		result.Error = e.Error()
		return result, e
	}
	j, u, e := Decode(out.Stdout, len(q.Gold.Rubric))
	result.JudgeUsage = u
	for _, a := range out.History {
		var prior struct {
			Usage agent.Usage `json:"usage"`
		}
		_ = json.Unmarshal(a.Stdout, &prior)
		result.JudgeUsage.Input += prior.Usage.Input
		result.JudgeUsage.CacheCreation += prior.Usage.CacheCreation
		result.JudgeUsage.CacheRead += prior.Usage.CacheRead
		result.JudgeUsage.Output += prior.Usage.Output
	}
	if e != nil {
		result.Error = e.Error()
		return result, e
	}
	result.Items = j.Items
	for _, it := range j.Items {
		result.Score += it.Score
	}
	result.Score /= float64(len(j.Items))
	result.Answered = result.Score >= 0.6
	return result, nil
}

type HandScore struct {
	QID   string    `json:"qid"`
	Arm   string    `json:"arm"`
	Rep   int       `json:"rep"`
	Items []float64 `json:"items"`
}
type Calibration struct {
	Compared  int     `json:"compared"`
	Agreed    int     `json:"agreed"`
	Agreement float64 `json:"agreement"`
	Trusted   bool    `json:"trusted"`
}

func Calibrate(results []Result, hand []HandScore) (Calibration, error) {
	c := Calibration{}
	index := map[string]Result{}
	key := func(q, a string, r int) string { return fmt.Sprintf("%s/%s/%d", q, a, r) }
	for _, r := range results {
		index[key(r.Record.QID, r.Record.Arm, r.Record.Rep)] = r
	}
	seen := map[string]bool{}
	for _, h := range hand {
		k := key(h.QID, h.Arm, h.Rep)
		r, ok := index[k]
		if !ok || seen[k] || r.Error != "" || len(r.Items) != len(h.Items) {
			return c, fmt.Errorf("unmatched or invalid calibration row %s", k)
		}
		seen[k] = true
		for i, v := range h.Items {
			if v != 0 && v != 0.5 && v != 1 {
				return c, fmt.Errorf("invalid hand score")
			}
			c.Compared++
			if v == r.Items[i].Score {
				c.Agreed++
			}
		}
	}
	if c.Compared == 0 {
		return c, fmt.Errorf("empty calibration")
	}
	c.Agreement = float64(c.Agreed) / float64(c.Compared)
	c.Trusted = c.Agreement >= 0.85
	return c, nil
}
