package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/mcp"
)

func TestMCPModes(t *testing.T) {
	code := []string{"callers", "config", "def", "explain", "flow", "impact", "impls", "outline", "pkg", "refs", "search", "tests", "where"}
	for _, mode := range []string{"", "code", "verbs", "all"} {
		t.Run(mode, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir()}
			cfg.MCP.Tools = mode
			registry, instructions, closeRegistry, err := newMCPRegistry(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer closeRegistry()
			var out bytes.Buffer
			server := mcp.NewServerWithIO(registry, strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\"}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}\n"), &out)
			server.SetInstructions(instructions)
			if err := server.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			dec := json.NewDecoder(&out)
			var init struct{ Result struct{ Instructions string } }
			if err := dec.Decode(&init); err != nil {
				t.Fatal(err)
			}
			if init.Result.Instructions != instructions || instructions == "" {
				t.Fatal("missing instructions")
			}
			var list struct {
				Result struct {
					Tools []struct {
						Name, Description string
						InputSchema       map[string]any
					}
				}
			}
			if err := dec.Decode(&list); err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, tool := range list.Result.Tools {
				names = append(names, tool.Name)
				if mode == "code" || mode == "" {
					if len(tool.Description) == 0 || len(tool.Description) > 300 || strings.Count(tool.Description, ".") > 2 {
						t.Errorf("description %s: %s", tool.Name, tool.Description)
					}
					if tool.InputSchema == nil {
						t.Errorf("missing schema: %s", tool.Name)
					}
					if tool.Name == "config" && !strings.Contains(tool.Description, "environment") {
						t.Error("config must look up keys")
					}
				}
			}
			slices.Sort(names)
			switch mode {
			case "", "code":
				if !slices.Equal(names, code) {
					t.Fatalf("code tools: %v", names)
				}
				for _, phrase := range []string{"path:line", "six", "grep", "body", "comma"} {
					if !strings.Contains(instructions, phrase) {
						t.Errorf("instructions missing %q", phrase)
					}
				}
			case "verbs":
				if !slices.Equal(names, []string{"brief", "find", "show"}) {
					t.Fatalf("document tools: %v", names)
				}
			case "all":
				for _, name := range append(code, "find_symbol", "find", "brief", "show", "query_file_symbols", "get_graph_overview") {
					if !slices.Contains(names, name) {
						t.Errorf("all missing %s: %v", name, names)
					}
				}
			}
		})
	}
	cfg := &config.Config{}
	cfg.MCP.Tools = "typo"
	if _, _, _, err := newMCPRegistry(cfg); err == nil {
		t.Fatal("accepted invalid mode")
	}
}
