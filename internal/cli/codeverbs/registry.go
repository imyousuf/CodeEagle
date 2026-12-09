// Package codeverbs owns code-reading verbs and their transport-neutral registry.
// Add a verb in its own file with Register; CLI, daemon and MCP enumerate this
// registry without adding another switch or importing the parent cli package.
//
// Handlers read the caller's roots and branch from the view context. That same
// context may carry an optional vector searcher (WithVectors / Vectors). Where
// fuses it with keyword ranking. A nil searcher is keyword search, not an
// error, and the daemon protocol gains no field for it.
package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"github.com/imyousuf/CodeEagle/internal/agents"
	"github.com/imyousuf/CodeEagle/internal/answer"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/spf13/cobra"
)

type Handler func(context.Context, graph.Store, json.RawMessage) (json.RawMessage, error)
type Dispatch func(context.Context, string, json.RawMessage) (json.RawMessage, error)
type Verb struct {
	Name, Op string
	CLI      func() *cobra.Command
	MCP      agents.Tool
	Handle   Handler
}

var registry = struct {
	sync.RWMutex
	verbs map[string]Verb
}{verbs: map[string]Verb{}}

func Register(v Verb) {
	if v.Name == "" || v.Op == "" || v.CLI == nil || v.MCP == nil || v.Handle == nil {
		panic("incomplete code verb")
	}
	registry.Lock()
	defer registry.Unlock()
	for _, old := range registry.verbs {
		if old.Op == v.Op || old.Name == v.Name {
			panic("duplicate code verb: " + v.Name)
		}
	}
	registry.verbs[v.Op] = v
}
func Lookup(op string) (Verb, bool) {
	registry.RLock()
	defer registry.RUnlock()
	v, ok := registry.verbs[op]
	return v, ok
}
func All() []Verb {
	registry.RLock()
	defer registry.RUnlock()
	out := make([]Verb, 0, len(registry.verbs))
	for _, v := range registry.verbs {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

type dispatchKey struct{}

func withDispatch(ctx context.Context, d Dispatch) context.Context {
	return context.WithValue(ctx, dispatchKey{}, d)
}
func call(ctx context.Context, op string, r Request) (json.RawMessage, error) {
	d, ok := ctx.Value(dispatchKey{}).(Dispatch)
	if !ok {
		return nil, fmt.Errorf("code verb dispatcher unavailable")
	}
	b, e := json.Marshal(r)
	if e != nil {
		return nil, e
	}
	return d(ctx, op, b)
}
func Commands(d Dispatch) []*cobra.Command {
	var out []*cobra.Command
	for _, v := range All() {
		c := v.CLI()
		run := c.RunE
		c.RunE = func(cmd *cobra.Command, args []string) error {
			prior := cmd.Context()
			cmd.SetContext(withDispatch(prior, d))
			defer cmd.SetContext(prior)
			return run(cmd, args)
		}
		out = append(out, c)
	}
	return out
}

type boundTool struct {
	agents.Tool
	dispatch Dispatch
}

func (t boundTool) Execute(ctx context.Context, args map[string]any) (string, bool) {
	return t.Tool.Execute(withDispatch(ctx, t.dispatch), args)
}
func Tools(d Dispatch) []agents.Tool {
	var out []agents.Tool
	for _, v := range All() {
		out = append(out, boundTool{v.MCP, d})
	}
	return out
}

// Stamp adds the snapshot envelope to every registered verb's object response.
func Stamp(op string, payload json.RawMessage, view string, generation uint64, pending int) (json.RawMessage, error) {
	if _, ok := Lookup(op); !ok {
		return payload, nil
	}
	var obj map[string]json.RawMessage
	if e := json.Unmarshal(payload, &obj); e != nil {
		return nil, e
	}
	if obj == nil {
		return nil, fmt.Errorf("code verb response must be an object")
	}
	obj["view"], _ = json.Marshal(view)
	obj["generation"], _ = json.Marshal(generation)
	obj["pending_embeddings"], _ = json.Marshal(pending)
	return json.Marshal(obj)
}
func register(name, description string, h Handler) {
	Register(Verb{Name: name, Op: name, CLI: func() *cobra.Command { return command(name, description) }, MCP: tool{name, description}, Handle: h})
}
func command(name, description string) *cobra.Command {
	r := Request{}
	cmd := &cobra.Command{Use: name + " <target>...", Short: description, Args: cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		r.Names = answer.SplitNames(args)
		data, e := call(cmd.Context(), name, r)
		if e != nil {
			return e
		}
		return renderPayload(cmd.OutOrStdout(), data, r)
	}}
	cmd.Flags().BoolVar(&r.JSON, "json", false, "print structured JSON")
	cmd.Flags().BoolVar(&r.Fresh, "fresh", false, "index latest changes before answering")
	cmd.Flags().IntVar(&r.Budget, "budget", answer.DefaultBudget, "maximum characters of text output")
	cmd.Flags().IntVar(&r.Limit, "limit", 100, "maximum items per section (up to 1000)")
	cmd.Flags().StringVar(&r.In, "in", "", "restrict definitions to a repository-relative file or directory")
	if name == "def" {
		cmd.Flags().BoolVar(&r.Body, "body", false, "include the body for a single unambiguous definition")
	}
	return cmd
}

type tool struct{ name, description string }

func (t tool) Name() string { return t.name }
func (t tool) Description() string {
	return t.description + ". Returns compact text by default; json=true returns structured data."
}
func (t tool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"target": map[string]any{"type": "string"}, "names": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "body": map[string]any{"type": "boolean"}, "in": map[string]any{"type": "string"}, "json": map[string]any{"type": "boolean"}, "fresh": map[string]any{"type": "boolean"}, "budget": map[string]any{"type": "integer", "minimum": 1}, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000}}, "anyOf": []any{map[string]any{"required": []string{"target"}}, map[string]any{"required": []string{"names"}}}}
}
func (t tool) Execute(ctx context.Context, args map[string]any) (string, bool) {
	b, e := json.Marshal(args)
	if e != nil {
		return e.Error(), false
	}
	var r Request
	if e = json.Unmarshal(b, &r); e != nil {
		return e.Error(), false
	}
	data, e := call(ctx, t.name, r)
	if e != nil {
		return e.Error(), false
	}
	var out bytes.Buffer
	e = renderPayload(&out, data, r)
	if e != nil {
		return e.Error(), false
	}
	return out.String(), true
}
