package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

var kinds = []string{"codeeagle", "grep", "glob", "read", "bash_other"}

func toolKind(name string, input json.RawMessage) string {
	switch name {
	case "Grep":
		return "grep"
	case "Glob":
		return "glob"
	case "Read":
		return "read"
	case "Bash":
		var v struct{ Command string }
		_ = json.Unmarshal(input, &v)
		// Agents chain several commands in one call ("codeeagle callers X;
		// echo ---; codeeagle def X"). Classify by the commands each segment
		// starts with: any codeeagle segment makes it a codeeagle call, else
		// any grep segment a grep call.
		kind := ""
		for _, seg := range strings.FieldsFunc(v.Command, func(r rune) bool { return strings.ContainsRune(";|&\n", r) }) {
			words := strings.Fields(seg)
			if len(words) == 0 {
				continue
			}
			switch filepath.Base(words[0]) {
			case "codeeagle":
				return "codeeagle"
			case "rg", "grep":
				kind = "grep"
			case "git":
				if len(words) > 1 && words[1] == "grep" {
					kind = "grep"
				}
			}
		}
		if kind != "" {
			return kind
		}
	}
	if strings.HasPrefix(name, "mcp__codeeagle__") {
		return "codeeagle"
	}
	return "bash_other"
}

type block struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	Text      string          `json:"text"`
}

func contentChars(b json.RawMessage) int {
	var s string
	if json.Unmarshal(b, &s) == nil {
		return utf8.RuneCountInString(s)
	}
	var blocks []block
	if json.Unmarshal(b, &blocks) == nil {
		n := 0
		for _, b := range blocks {
			n += utf8.RuneCountInString(b.Text)
			if len(b.Content) > 0 {
				n += contentChars(b.Content)
			}
		}
		return n
	}
	return utf8.RuneCount(b)
}

// Parse consumes non-partial stream-json events. Result usage is authoritative;
// assistant usage is only a fallback, deduplicated by message id.
func Parse(r io.Reader) (Record, error) {
	out := Record{ToolCalls: map[string]int{}, ToolOutputChars: map[string]int{}}
	for _, k := range kinds {
		out.ToolCalls[k] = 0
		out.ToolOutputChars[k] = 0
	}
	tools := map[string]string{}
	results := map[string]int{}
	messages := map[string]Usage{}
	final := false
	var finalUsage *Usage
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 4096), 32<<20)
	for s.Scan() {
		if strings.TrimSpace(s.Text()) == "" {
			continue
		}
		var e struct {
			Type       string          `json:"type"`
			Subtype    string          `json:"subtype"`
			RawMessage json.RawMessage `json:"message"`
			Message    struct {
				ID      string  `json:"id"`
				Content []block `json:"content"`
				Usage   Usage   `json:"usage"`
			} `json:"-"`
			Result     string   `json:"result"`
			IsError    bool     `json:"is_error"`
			Errors     []string `json:"errors"`
			NumTurns   int      `json:"num_turns"`
			DurationMS int64    `json:"duration_ms"`
			Cost       float64  `json:"total_cost_usd"`
			Usage      *Usage   `json:"usage"`
		}
		if err := json.Unmarshal(s.Bytes(), &e); err != nil {
			return out, fmt.Errorf("stream event: %w", err)
		}
		// Assistant and user events carry an object; system events such as
		// permission_denied carry a plain string, which is not a message body.
		if len(e.RawMessage) > 0 && e.RawMessage[0] == '{' {
			if err := json.Unmarshal(e.RawMessage, &e.Message); err != nil {
				return out, fmt.Errorf("stream event message: %w", err)
			}
		}
		if e.Type == "system" && e.Subtype == "permission_denied" {
			out.PermissionDenials++
		}
		switch e.Type {
		case "assistant", "user":
			if e.Type == "assistant" && e.Message.ID != "" {
				messages[e.Message.ID] = e.Message.Usage
			}
			for _, b := range e.Message.Content {
				switch b.Type {
				case "tool_use":
					if _, ok := tools[b.ID]; !ok {
						k := toolKind(b.Name, b.Input)
						tools[b.ID] = k
						out.ToolCalls[k]++
					}
				case "tool_result":
					if _, ok := results[b.ToolUseID]; !ok {
						results[b.ToolUseID] = contentChars(b.Content)
					}
				}
			}
		case "result":
			if final {
				return out, fmt.Errorf("multiple result events")
			}
			final = true
			out.Answer = e.Result
			out.NumTurns = e.NumTurns
			out.DurationMS = e.DurationMS
			out.Cost = e.Cost
			finalUsage = e.Usage
			if e.IsError || strings.HasPrefix(e.Subtype, "error") {
				out.Error = strings.Join(e.Errors, "; ")
				if out.Error == "" {
					out.Error = e.Subtype + ": " + e.Result
				}
			}
		}
	}
	if err := s.Err(); err != nil {
		return out, err
	}
	for id, n := range results {
		k, ok := tools[id]
		if !ok {
			k = "bash_other"
		}
		out.ToolOutputChars[k] += n
	}
	u := Usage{}
	if finalUsage != nil {
		u = *finalUsage
	} else {
		for _, m := range messages {
			u.Input += m.Input
			u.CacheRead += m.CacheRead
			u.CacheCreation += m.CacheCreation
			u.Output += m.Output
		}
	}
	out.InputTokens = u.Input
	out.CacheReadTokens = u.CacheRead
	out.CacheCreationTokens = u.CacheCreation
	out.OutputTokens = u.Output
	out.FilesCited = AnswerList(out.Answer, "FILES")
	out.SymbolsCited = AnswerList(out.Answer, "SYMBOLS")
	if !final {
		return out, fmt.Errorf("stream ended without result event")
	}
	return out, nil
}

var citationSuffix = regexp.MustCompile(`:[0-9]+(?:-[0-9]+)?$`)

func AnswerList(answer, label string) []string {
	var out []string
	seen := map[string]bool{}
	active := false
	for _, line := range strings.Split(answer, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, label+":") {
			active = true
			line = strings.TrimSpace(strings.TrimPrefix(line, label+":"))
		} else if strings.HasPrefix(line, "FILES:") || strings.HasPrefix(line, "SYMBOLS:") {
			active = false
		}
		if !active || line == "" {
			continue
		}
		line = strings.TrimLeft(line, "-* ")
		for _, v := range strings.Split(line, ",") {
			v = strings.Trim(strings.TrimSpace(v), "`\"[] ")
			if label == "FILES" {
				v = citationSuffix.ReplaceAllString(v, "")
				v = strings.TrimPrefix(v, "./")
			}
			if v != "" && !strings.EqualFold(v, "none") && !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	return out
}
