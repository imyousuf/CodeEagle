// Package schema is the shared, versioned contract for retrieval and agent evals.
package schema

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

type Question struct {
	ID       string  `json:"id"`
	Category string  `json:"category"`
	Question string  `json:"question"`
	Gold     Gold    `json:"gold"`
	Probes   []Probe `json:"probes,omitempty"`
	Branch   string  `json:"branch,omitempty"`
	Notes    string  `json:"notes,omitempty"`
}
type Gold struct {
	Files         []string     `json:"files"`
	Symbols       []string     `json:"symbols"`
	Rubric        []RubricItem `json:"rubric"`
	RequiredFiles []string     `json:"required_files"`
	ContextFiles  []string     `json:"context_files,omitempty"`
	Verified      bool         `json:"verified"`
}
type RubricItem struct {
	Text       string `json:"text"`
	Evidence   string `json:"evidence"` // repo-relative path:line
	Identifier string `json:"identifier,omitempty"`
}
type Probe struct {
	Verb   string `json:"verb"`
	Query  string `json:"query"`
	Manual bool   `json:"manual,omitempty"`
}

func Load(path string) ([]Question, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 4096), 4<<20)
	var out []Question
	seen := map[string]bool{}
	line := 0
	for s.Scan() {
		line++
		if len(s.Bytes()) == 0 {
			continue
		}
		var q Question
		if e := json.Unmarshal(s.Bytes(), &q); e != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, line, e)
		}
		if q.ID == "" || q.Category == "" || q.Question == "" || seen[q.ID] {
			return nil, fmt.Errorf("%s:%d: missing fields or duplicate id %q", path, line, q.ID)
		}
		seen[q.ID] = true
		out = append(out, q)
	}
	if s.Err() != nil {
		return nil, s.Err()
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty question set")
	}
	return out, nil
}
