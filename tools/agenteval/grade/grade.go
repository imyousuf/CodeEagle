// Package grade scores saved answers against blinded evidence-backed rubrics.
package grade

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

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

var citation = regexp.MustCompile("([A-Za-z0-9_./@+-]+):([0-9]+)(?:-([0-9]+))?")

func safeFile(repo, path string) (string, error) {
	if filepath.IsAbs(path) {
		return "", fmt.Errorf("absolute evidence path")
	}
	base, e := filepath.EvalSymlinks(repo)
	if e != nil {
		return "", e
	}
	full, e := filepath.EvalSymlinks(filepath.Join(base, filepath.FromSlash(path)))
	if e != nil {
		return "", e
	}
	rel, e := filepath.Rel(base, full)
	if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("evidence escapes repository")
	}
	return full, nil
}
func readLines(repo, path string) ([]string, error) {
	p, e := safeFile(repo, path)
	if e != nil {
		return nil, e
	}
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
func InvalidCitations(repo, answer string) []string {
	var bad []string
	seen := map[string]bool{}
	for _, m := range citation.FindAllStringSubmatch(answer, -1) {
		path := strings.TrimSpace(m[1])
		start, _ := strconv.Atoi(m[2])
		end := start
		if m[3] != "" {
			end, _ = strconv.Atoi(m[3])
		}
		lines, e := readLines(repo, path)
		if e != nil || start < 1 || end < start || end > len(lines) {
			s := strings.TrimSpace(m[0])
			if !seen[s] {
				seen[s] = true
				bad = append(bad, s)
			}
		}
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
