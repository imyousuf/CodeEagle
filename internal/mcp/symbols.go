package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/imyousuf/CodeEagle/internal/agents"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/search"
)

type SymbolQuery func(context.Context, search.SymbolRequest) (*search.SymbolResult, error)
type symbolTool struct {
	method string
	query  SymbolQuery
}

// NewSymbolTools exposes the same indexed operations as the CLI. Every reply
// carries the snapshot's view, generation and pending embedding count.
func NewSymbolTools(query SymbolQuery) []agents.Tool {
	var tools []agents.Tool
	for _, method := range []string{"find_symbol", "refs", "callers", "impls"} {
		tools = append(tools, &symbolTool{method, query})
	}
	return tools
}
func (t *symbolTool) Name() string { return t.method }
func (t *symbolTool) Description() string {
	switch t.method {
	case "find_symbol":
		return "Find definitions by exact symbol name, qualified name or node ID."
	case "refs":
		return "Find indexed references and incoming graph relationships to a symbol, including unresolved reference evidence."
	case "callers":
		return "Find callers with resolved incoming CALLS edges to a symbol."
	default:
		return "Find implementations with resolved incoming IMPLEMENTS edges to an interface."
	}
}
func (t *symbolTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "required": []string{"name"}, "properties": map[string]any{"fresh": map[string]any{"type": "boolean", "default": false, "description": "Index the caller's latest save before answering"}, "name": map[string]any{"type": "string", "description": "Exact simple or qualified symbol name, or node ID"}, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "default": 20}}}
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
	result, err := t.query(ctx, r)
	if err != nil {
		return fmt.Sprint(err), false
	}
	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Sprint(err), false
	}
	return string(data), true
}
