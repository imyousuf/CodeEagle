package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/imyousuf/CodeEagle/internal/agents"
	"github.com/imyousuf/CodeEagle/internal/answer"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/search"
)

type SymbolQuery func(context.Context, search.SymbolRequest) (*search.SymbolResult, error)
type symbolTool struct {
	method string
	query  SymbolQuery
	roots  []string
}

// NewSymbolTools exposes the same indexed operations as the CLI. roots are
// repository paths. Text output prints them repo-relative and, when a hit
// has no source text, reads that line from the working tree. Every reply
// carries the snapshot's view, generation and pending embedding count.
func NewSymbolTools(query SymbolQuery, roots ...string) []agents.Tool {
	var clean []string
	for _, root := range roots {
		if root != "" {
			clean = append(clean, root)
		}
	}
	var tools []agents.Tool
	for _, method := range []string{"find_symbol", "refs", "callers", "impls"} {
		tools = append(tools, &symbolTool{method: method, query: query, roots: clean})
	}
	return tools
}
func (t *symbolTool) Name() string { return t.method }
func (t *symbolTool) Description() string {
	var lead string
	switch t.method {
	case "find_symbol":
		lead = "Find definitions by exact symbol name, qualified name or node ID."
	case "refs":
		lead = "Find indexed references and incoming graph relationships to a symbol, including unresolved reference evidence."
	case "callers":
		lead = "Find callers with resolved incoming CALLS edges to a symbol."
	default:
		lead = "Find implementations with resolved incoming IMPLEMENTS edges to an interface."
	}
	return lead + " The reply is compact text (repo-relative paths, tests collapsed, 2000 character budget). Set json to true for the historical JSON object. name may be several symbols separated by commas."
}
func (t *symbolTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "required": []string{"name"}, "properties": map[string]any{
		"fresh":  map[string]any{"type": "boolean", "default": false, "description": "Index the caller's latest save before answering"},
		"name":   map[string]any{"type": "string", "description": "Exact simple or qualified symbol name, node ID, or several separated by commas"},
		"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "default": 20},
		"json":   map[string]any{"type": "boolean", "default": false, "description": "Return the historical JSON object instead of compact text"},
		"tests":  map[string]any{"type": "boolean", "default": false, "description": "List test sites instead of one summary line"},
		"ids":    map[string]any{"type": "boolean", "default": false, "description": "Include node IDs in text output"},
		"budget": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000, "default": 2000, "description": "Maximum characters of text output"},
	}}
}
func (t *symbolTool) Execute(ctx context.Context, args map[string]any) (string, bool) {
	name, ok := args["name"].(string)
	if !ok || name == "" {
		return "name is required", false
	}
	r := search.SymbolRequest{Method: t.method, Name: name}
	if value, ok := args["fresh"]; ok {
		fresh, ok := value.(bool)
		if !ok {
			return "fresh must be a boolean", false
		}
		ctx = daemon.WithFresh(ctx, fresh)
	}
	if value, ok := args["limit"]; ok {
		switch n := value.(type) {
		case float64:
			if n != float64(int(n)) || n < 1 || n > 200 {
				return "limit must be an integer from 1 to 200", false
			}
			r.Limit = int(n)
		case int:
			if n < 1 || n > 200 {
				return "limit must be an integer from 1 to 200", false
			}
			r.Limit = n
		default:
			return "limit must be an integer", false
		}
	}
	asJSON, ok := optionalBool(args, "json")
	if !ok {
		return "json must be a boolean", false
	}
	showTests, ok := optionalBool(args, "tests")
	if !ok {
		return "tests must be a boolean", false
	}
	ids, ok := optionalBool(args, "ids")
	if !ok {
		return "ids must be a boolean", false
	}
	budget, ok, msg := optionalInt(args, "budget", 1, 1000000)
	if !ok {
		return msg, false
	}
	names := answer.SplitNames([]string{name})
	if len(names) == 0 {
		return "name is required", false
	}
	var queries []answer.Query
	for _, one := range names {
		req := r
		req.Name = one
		result, err := t.query(ctx, req)
		if err != nil {
			return fmt.Sprint(err), false
		}
		q := answer.Query{Name: one, Result: result}
		if !asJSON && t.method != "find_symbol" {
			defs, err := t.query(ctx, search.SymbolRequest{Method: "find_symbol", Name: one, Limit: 50})
			if err != nil {
				return fmt.Sprint(err), false
			}
			if defs != nil {
				q.Defs = defs.Results
			}
		}
		queries = append(queries, q)
	}
	a := answer.Answer{Method: t.method, Queries: queries}
	if asJSON {
		// json.Marshal, not an encoder: historical MCP replies have no trailing newline.
		data, err := json.Marshal(a.JSONResult())
		if err != nil {
			return fmt.Sprint(err), false
		}
		return string(data), true
	}
	tests := answer.TestsCollapse
	if showTests {
		tests = answer.TestsShow
	}
	var buf bytes.Buffer
	root := ""
	if len(t.roots) > 0 {
		root = t.roots[0]
	}
	if err := answer.Render(&buf, a, answer.Opts{
		Budget: budget, Format: answer.FormatText, Root: root, Roots: t.roots,
		Tests: tests, IDs: ids, Limit: r.Limit,
	}); err != nil {
		return fmt.Sprint(err), false
	}
	return buf.String(), true
}

func optionalBool(args map[string]any, key string) (bool, bool) {
	value, ok := args[key]
	if !ok {
		return false, true
	}
	b, ok := value.(bool)
	return b, ok
}

func optionalInt(args map[string]any, key string, min, max int) (int, bool, string) {
	value, ok := args[key]
	if !ok {
		return 0, true, ""
	}
	var n int
	switch v := value.(type) {
	case float64:
		if v != float64(int(v)) {
			return 0, false, key + " must be an integer"
		}
		n = int(v)
	case int:
		n = v
	default:
		return 0, false, key + " must be an integer"
	}
	if n < min || (max > 0 && n > max) {
		if max > 0 {
			return 0, false, fmt.Sprintf("%s must be an integer from %d to %d", key, min, max)
		}
		return 0, false, fmt.Sprintf("%s must be an integer >= %d", key, min)
	}
	return n, true, ""
}
