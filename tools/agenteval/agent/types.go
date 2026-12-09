// Package agent runs subscription-backed, isolated Claude Code evaluations.
package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

type Item struct {
	Text     string `json:"item"`
	Evidence string `json:"evidence"`
}

func (i *Item) UnmarshalJSON(b []byte) error {
	var v struct{ Item, Text, Evidence string }
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	i.Text, i.Evidence = v.Item, v.Evidence
	if i.Text == "" {
		i.Text = v.Text
	}
	return nil
}

type Question struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Question string `json:"question"`
	Branch   string `json:"branch,omitempty"`
	Gold     struct {
		Rubric        []Item   `json:"rubric"`
		RequiredFiles []string `json:"required_files"`
		ContextFiles  []string `json:"context_files"`
		Verified      bool     `json:"verified"`
	} `json:"gold"`
}

func LoadQuestions(path string) ([]Question, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var qs []Question
	seen := map[string]bool{}
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 4096), 8<<20)
	for s.Scan() {
		if strings.TrimSpace(s.Text()) == "" {
			continue
		}
		var q Question
		if err := json.Unmarshal(s.Bytes(), &q); err != nil {
			return nil, err
		}
		if !SafeID(q.ID) || seen[q.ID] || q.Question == "" || q.Category == "" {
			return nil, fmt.Errorf("invalid or duplicate question %q", q.ID)
		}
		seen[q.ID] = true
		qs = append(qs, q)
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	if len(qs) == 0 {
		return nil, fmt.Errorf("empty question set")
	}
	return qs, nil
}
func SafeID(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

type Usage struct {
	Input         int64 `json:"input_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
	Output        int64 `json:"output_tokens"`
}
type Record struct {
	RunID               string          `json:"run_id"`
	QID                 string          `json:"qid"`
	Category            string          `json:"category"`
	Arm                 string          `json:"arm"`
	Rep                 int             `json:"rep"`
	Model               string          `json:"model"`
	CCVersion           string          `json:"cc_version"`
	CECommit            string          `json:"ce_commit"`
	IndexGeneration     json.RawMessage `json:"index_generation"`
	Repo                string          `json:"repo"`
	NumTurns            int             `json:"num_turns"`
	ToolCalls           map[string]int  `json:"tool_calls"`
	PermissionDenials   int             `json:"permission_denials,omitempty"`
	ToolOutputChars     map[string]int  `json:"tool_output_chars"`
	InputTokens         int64           `json:"input_tokens"`
	CacheCreationTokens int64           `json:"cache_creation_tokens"`
	CacheReadTokens     int64           `json:"cache_read_tokens"`
	OutputTokens        int64           `json:"output_tokens"`
	Cost                float64         `json:"total_cost_usd"`
	DurationMS          int64           `json:"duration_ms"`
	WallDurationMS      int64           `json:"wall_duration_ms"`
	Answer              string          `json:"answer"`
	FilesCited          []string        `json:"files_cited"`
	SymbolsCited        []string        `json:"symbols_cited"`
	Error               string          `json:"error,omitempty"`
	Attempts            int             `json:"attempts"`
	CacheMode           string          `json:"cache_mode"`
	DaemonServed        bool            `json:"daemon_served"`
}
