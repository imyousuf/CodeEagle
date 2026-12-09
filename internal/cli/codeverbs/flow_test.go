package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
	"github.com/imyousuf/CodeEagle/internal/parser/python"
	"github.com/imyousuf/CodeEagle/internal/parser/typescript"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
)

func TestFlowFromIndexedSource(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	registry := parser.NewRegistry()
	registry.Register(python.NewParser())
	registry.Register(typescript.NewParser())
	registry.Register(manifest.NewParser())
	idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, ParserRegistry: registry, RepoRoots: []string{root}, Logger: func(string, ...any) {}})
	files := map[string]string{
		"web/package.json":              `{"name":"web"}`,
		"web/client.ts":                 "export function requestTools() { return fetch(`${base}/api/tools`); }\n",
		"services/api/pyproject.toml":   "[project]\nname='api'\n",
		"services/api/app.py":           "app.include_router(router, prefix='/api')\n",
		"services/api/routes.py":        "import requests\n@router.get('/tools')\ndef handle_tools():\n    return requests.get(f'{TOOLS_BASE}/tools-mgmt-service/v1/tools/{tool_id}')\n",
		"services/tools/pyproject.toml": "[project]\nname='tools'\n",
		"services/tools/app.py":         "app.include_router(router, prefix='/tools-mgmt-service')\n",
		"services/tools/routes.py":      "@router.get('/v1/tools/{tool_id}')\ndef read_tool(tool_id):\n    return tool_id\n",
	}
	for file, body := range files {
		full := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := idx.IndexFile(ctx, full); err != nil {
			t.Fatal(err)
		}
	}
	l := linker.NewLinker(s, nil, nil, false)
	phases, _ := l.PhasesByName("endpoints", "api_calls", "calls")
	if _, err := l.RunPhases(ctx, phases); err != nil {
		t.Fatal(err)
	}
	v, _ := Lookup("flow")
	raw, err := v.Handle(WithView(ctx, []string{root}, "main"), s, json.RawMessage(`{"target":"/api/tools"}`))
	if err != nil {
		t.Fatal(err)
	}
	var res FlowResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 1 || len(res.Entries[0].Upstream) != 1 || len(res.Entries[0].Downstream) != 1 {
		t.Fatalf("indexed flow missing: %s", raw)
	}
	up := res.Entries[0].Upstream[0]
	down := res.Entries[0].Downstream[0]
	if up.Nodes[0].Name != "requestTools" || up.Nodes[0].Service != "web" || down.Nodes[len(down.Nodes)-1].Service != "tools" {
		t.Fatalf("wrong services or handlers: %s", raw)
	}
	for _, pair := range [][2]string{{"web", "api"}, {"api", "tools"}} {
		services, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeService, NamePattern: pair[0]})
		if err != nil || len(services) != 1 {
			t.Fatalf("services %v %v", services, err)
		}
		es, err := s.GetEdges(ctx, services[0].ID, graph.EdgeDependsOn)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range es {
			n, err := s.GetNode(ctx, e.TargetID)
			if err == nil && n.Name == pair[1] {
				found = true
			}
		}
		if !found {
			t.Errorf("missing dependency %v", pair)
		}
	}
}

func TestFlowHandlerIsNotRouteRegistrar(t *testing.T) {
	s := flowFixture(t)
	ctx := context.Background()
	if err := s.DeleteEdge(ctx, "handles"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddNode(ctx, &graph.Node{ID: "registrar", Type: graph.NodeFunction, Name: "registerRoutes", FilePath: "services/api/routes.py"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddEdge(ctx, &graph.Edge{ID: "registers", Type: graph.EdgeExposes, SourceID: "registrar", TargetID: "route"}); err != nil {
		t.Fatal(err)
	}
	v, _ := Lookup("flow")
	raw, err := v.Handle(ctx, s, json.RawMessage(`{"target":"/api/tools"}`))
	if err != nil {
		t.Fatal(err)
	}
	var res FlowResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Entries[0].Downstream) != 1 || res.Entries[0].Downstream[0].Nodes[1].ID != "handler" || res.Entries[0].Downstream[0].Confidence != "low" {
		t.Fatalf("registrar used as handler: %s", raw)
	}
}

func flowFixture(t *testing.T) graph.Store {
	t.Helper()
	s := memstore.New()
	t.Cleanup(func() { s.Close() })
	nodes := []*graph.Node{
		{ID: "web-service", Type: graph.NodeService, Name: "web", FilePath: "web/package.json"},
		{ID: "api-service", Type: graph.NodeService, Name: "api", FilePath: "services/api/pyproject.toml"},
		{ID: "tools-service", Type: graph.NodeService, Name: "tools", FilePath: "services/tools/pyproject.toml"},
		{ID: "caller", Type: graph.NodeFunction, Name: "onClick", FilePath: "web/view.ts", Line: 2, EndLine: 8},
		{ID: "client", Type: graph.NodeFunction, Name: "loadTools", FilePath: "web/client.ts", Line: 10, EndLine: 20},
		{ID: "web-call", Type: graph.NodeDependency, Name: "GET /api/tools", FilePath: "web/client.ts", Line: 15, Properties: map[string]string{"kind": "api_call", "http_method": "GET", "path": "/api/tools"}},
		{ID: "route", Type: graph.NodeAPIEndpoint, Name: "GET /tools", FilePath: "services/api/routes.py", Line: 10, Properties: map[string]string{"http_method": "GET", "path": "/tools", "handler": "handle_tools"}},
		{ID: "mount", Type: graph.NodeVariable, Name: "router", FilePath: "services/api/app.py", Properties: map[string]string{"kind": "router_mount", "prefix": "/api"}},
		{ID: "handler", Type: graph.NodeFunction, Name: "handle_tools", FilePath: "services/api/routes.py", Line: 10, EndLine: 25},
		{ID: "helper", Type: graph.NodeFunction, Name: "fetch_tools", FilePath: "services/api/client.py", Line: 1, EndLine: 20},
		{ID: "tools-call", Type: graph.NodeDependency, Name: "GET */tools-mgmt-service/v1/tools/*", FilePath: "services/api/client.py", Line: 5, Properties: map[string]string{"kind": "api_call", "http_method": "GET", "path": "*/tools-mgmt-service/v1/tools/*"}},
		{ID: "tools-route", Type: graph.NodeAPIEndpoint, Name: "GET /v1/tools/{id}", FilePath: "services/tools/routes.py", Line: 4, Properties: map[string]string{"http_method": "GET", "path": "/v1/tools/{id}", "handler": "read_tool"}},
		{ID: "tools-mount", Type: graph.NodeVariable, Name: "router", FilePath: "services/tools/app.py", Properties: map[string]string{"kind": "router_mount", "prefix": "/tools-mgmt-service"}},
	}
	for _, n := range nodes {
		if err := s.AddNode(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []*graph.Edge{
		{ID: "click-load", Type: graph.EdgeCalls, SourceID: "caller", TargetID: "client"},
		{ID: "load-http", Type: graph.EdgeCalls, SourceID: "client", TargetID: "web-call"},
		{ID: "handles", Type: graph.EdgeExposes, SourceID: "handler", TargetID: "route"},
		{ID: "handler-helper", Type: graph.EdgeCalls, SourceID: "handler", TargetID: "helper"},
		{ID: "helper-http", Type: graph.EdgeCalls, SourceID: "helper", TargetID: "tools-call"},
	} {
		if err := s.AddEdge(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	l := linker.NewLinker(s, nil, nil, false)
	phases, _ := l.PhasesByName("endpoints", "api_calls")
	if _, err := l.RunPhases(context.Background(), phases); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFlowAcrossServices(t *testing.T) {
	s := flowFixture(t)
	v, ok := Lookup("flow")
	if !ok {
		t.Fatal("flow is not registered")
	}
	for _, target := range []string{"/api/tools", "handle_tools", "route"} {
		t.Run(target, func(t *testing.T) {
			request := Request{Target: target, Limit: 100}
			raw, _ := json.Marshal(request)
			data, err := v.Handle(context.Background(), s, raw)
			if err != nil {
				t.Fatal(err)
			}
			var res FlowResult
			if err := json.Unmarshal(data, &res); err != nil {
				t.Fatal(err)
			}
			if len(res.Entries) != 1 || len(res.Entries[0].Upstream) == 0 || len(res.Entries[0].Downstream) == 0 {
				t.Fatalf("missing flow: %s", data)
			}
			up, _ := json.Marshal(res.Entries[0].Upstream)
			down, _ := json.Marshal(res.Entries[0].Downstream)
			for _, name := range []string{"onClick", "loadTools", "web-call", "route"} {
				if !bytes.Contains(up, []byte(name)) {
					t.Errorf("missing upstream %s: %s", name, up)
				}
			}
			for _, name := range []string{"handle_tools", "fetch_tools", "tools-call", "tools-route"} {
				if !bytes.Contains(down, []byte(name)) {
					t.Errorf("missing downstream %s: %s", name, down)
				}
			}
			for _, paths := range [][]FlowPath{res.Entries[0].Upstream, res.Entries[0].Downstream} {
				for _, p := range paths {
					if len(p.Edges) != len(p.Nodes)-1 {
						t.Errorf("missing edge evidence: %+v", p)
					}
				}
			}
			var text bytes.Buffer
			if err := renderFlow(&text, data, request); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"upstream", "downstream", "web/client.ts:15", "services/api/client.py:5", "tools"} {
				if !strings.Contains(text.String(), want) {
					t.Errorf("missing %q in text: %s", want, text.String())
				}
			}
		})
	}
}

func TestFlowRegistryLimitsAndErrors(t *testing.T) {
	s := flowFixture(t)
	v, _ := Lookup("flow")
	raw, err := v.Handle(context.Background(), s, json.RawMessage(`{"target":"/api/tools","limit":1}`))
	if err != nil {
		t.Fatal(err)
	}
	var small bytes.Buffer
	if err := renderFlow(&small, raw, Request{Budget: 180}); err != nil {
		t.Fatal(err)
	}
	if len(small.String()) > 180 {
		t.Fatalf("budget exceeded: %q", small.String())
	}
	for _, input := range []string{`{}`, `{"target":"x","limit":1001}`, `{"target":"x","in":"../outside"}`, `{"target":"x","budget":-1}`} {
		if _, err := v.Handle(context.Background(), s, json.RawMessage(input)); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := v.Handle(ctx, s, json.RawMessage(`{"target":"/api/tools"}`)); err == nil {
		t.Fatal("ignored canceled context")
	}
	for _, method := range []string{"cli", "mcp"} {
		t.Run(method, func(t *testing.T) {
			dispatch := func(ctx context.Context, op string, raw json.RawMessage) (json.RawMessage, error) {
				if op != "flow" {
					t.Fatalf("op=%s", op)
				}
				return v.Handle(ctx, s, raw)
			}
			if method == "cli" {
				var out bytes.Buffer
				found := false
				for _, cmd := range Commands(dispatch) {
					if cmd.Name() == "flow" {
						found = true
						cmd.SetArgs([]string{"/api/tools", "--json"})
						cmd.SetOut(&out)
						if err := cmd.Execute(); err != nil {
							t.Fatal(err)
						}
					}
				}
				if !found || !json.Valid(out.Bytes()) || !bytes.Contains(out.Bytes(), []byte(`"downstream"`)) {
					t.Fatalf("CLI response %s", out.String())
				}
			} else {
				found := false
				for _, tool := range Tools(dispatch) {
					if tool.Name() == "flow" {
						found = true
						text, ok := tool.Execute(context.Background(), map[string]any{"target": "handle_tools"})
						if !ok || !strings.Contains(text, "downstream") {
							t.Fatalf("MCP response %s", text)
						}
					}
				}
				if !found {
					t.Fatal("flow MCP tool missing")
				}
			}
		})
	}
}

func TestFlowCycleAndTruncation(t *testing.T) {
	s := flowFixture(t)
	ctx := context.Background()
	if err := s.AddEdge(ctx, &graph.Edge{ID: "cycle", Type: graph.EdgeCalls, SourceID: "helper", TargetID: "handler"}); err != nil {
		t.Fatal(err)
	}
	v, _ := Lookup("flow")
	raw, err := v.Handle(ctx, s, json.RawMessage(`{"target":"handle_tools"}`))
	if err != nil {
		t.Fatal(err)
	}
	var res FlowResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Entries[0].Downstream) != 1 {
		t.Fatalf("cycle duplicated paths: %s", raw)
	}
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("deep%d", i)
		if err := s.AddNode(ctx, &graph.Node{ID: id, Type: graph.NodeFunction, Name: id, FilePath: "services/api/deep.py"}); err != nil {
			t.Fatal(err)
		}
		parent := "handler"
		if i > 0 {
			parent = fmt.Sprintf("deep%d", i-1)
		}
		if err := s.AddEdge(ctx, &graph.Edge{ID: parent + id, Type: graph.EdgeCalls, SourceID: parent, TargetID: id}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err = v.Handle(ctx, s, json.RawMessage(`{"target":"handle_tools"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if !res.Entries[0].Truncated {
		t.Fatalf("missing truncation: %s", raw)
	}
	var text bytes.Buffer
	if err := renderFlow(&text, raw, Request{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text.String(), "truncated") {
		t.Fatalf("truncation hidden: %s", text.String())
	}
}

func TestAPICallMethodAndAmbiguity(t *testing.T) {
	for _, tt := range []struct {
		name, callPath, method string
		eps                    []string
		want                   int
		low                    bool
	}{
		{"dynamic_mount", "*/tools-mgmt-service/v1/tools/*", "GET", []string{"GET /tools-mgmt-service/v1/tools/{id}"}, 1, false},
		{"method", "https://api.example/api/tools?limit=1", "POST", []string{"GET /api/tools", "POST /api/tools"}, 1, false},
		{"specific_method", "/api/tools", "GET", []string{"ANY /api/tools", "GET /api/tools"}, 1, false},
		{"segment_boundary", "/nottools", "GET", []string{"GET /tools"}, 0, false},
		{"case_sensitive", "/api/tools", "GET", []string{"GET /api/Tools"}, 0, false},
		{"raw_fallback", "*/gateway/api/tools", "GET", []string{"GET /api/tools"}, 1, true},
		{"longest_suffix", "/gateway/api/tools", "GET", []string{"GET /tools", "GET /api/tools"}, 1, false},
		{"collision", "/api/tools", "GET", []string{"GET /api/tools", "GET /api/tools"}, 2, true},
		{"unknown", "*", "GET", []string{"GET /api/tools"}, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := memstore.New()
			defer s.Close()
			ctx := context.Background()
			call := &graph.Node{ID: "call", Type: graph.NodeDependency, FilePath: "web/client.ts", Properties: map[string]string{"kind": "api_call", "path": tt.callPath, "http_method": tt.method}}
			if err := s.AddNode(ctx, call); err != nil {
				t.Fatal(err)
			}
			for i, p := range tt.eps {
				method, path, _ := strings.Cut(p, " ")
				id := string(rune('a' + i))
				n := &graph.Node{ID: id, Type: graph.NodeAPIEndpoint, FilePath: id + "/routes.py", Properties: map[string]string{"path": path, "http_method": method}}
				if tt.name == "raw_fallback" {
					n.Properties["full_path"] = "/unrelated/api/tools"
				}
				if err := s.AddNode(ctx, n); err != nil {
					t.Fatal(err)
				}
			}
			l := linker.NewLinker(s, nil, nil, false)
			phases, _ := l.PhasesByName("api_calls")
			if _, err := l.RunPhases(ctx, phases); err != nil {
				t.Fatal(err)
			}
			es, err := s.GetEdges(ctx, "call", graph.EdgeConsumes)
			if err != nil {
				t.Fatal(err)
			}
			if len(es) != tt.want {
				t.Fatalf("edges=%+v want%d", es, tt.want)
			}
			for _, e := range es {
				if (e.Properties["confidence"] == "low") != tt.low {
					t.Errorf("confidence: %+v", e)
				}
				if tt.name == "method" && e.TargetID != "b" {
					t.Errorf("wrong method: %+v", e)
				}
				if tt.name == "longest_suffix" && e.TargetID != "b" {
					t.Errorf("wrong suffix: %+v", e)
				}
			}
		})
	}
}
