package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

func TestSymbolAndKeywordDaemonAndDirectFallback(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{ConfigDir: root, Graph: config.GraphConfig{DBPath: filepath.Join(root, "db")}}
	o, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	ctx := context.Background()
	nodes := []*graph.Node{{ID: "run", Name: "Run", QualifiedName: "pkg.Run", Type: graph.NodeFunction, FilePath: "run.go"}, {ID: "call", Name: "AuthCaller", Type: graph.NodeFunction, FilePath: "call.go", Properties: map[string]string{"unresolved_calls": "Run"}}}
	for _, n := range nodes {
		if err := o.graph.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.graph.AddEdge(ctx, &graph.Edge{ID: "edge", SourceID: "call", TargetID: "run", Type: graph.EdgeCalls}); err != nil {
		t.Fatal(err)
	}
	if err := o.serve(ctx); err != nil {
		t.Fatal(err)
	}
	client, err := daemon.Discover(cfg.Graph.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"find_symbol", "refs", "callers", "impls"} {
		payload, _ := json.Marshal(search.SymbolRequest{Name: "Run"})
		response, err := client.Call(ctx, daemon.Request{Operation: method, Payload: payload})
		if err != nil {
			t.Fatal(err)
		}
		var result search.SymbolResult
		if err = json.Unmarshal(response.Payload, &result); err != nil {
			t.Fatal(err)
		}
		if result.Generation != response.Generation || result.View != response.View || result.Generation != 3 {
			t.Fatalf("inconsistent stamps: %+v %+v", result, response)
		}
	}
	remote := &daemon.GraphClient{Client: client}
	kw := kitsearch.KeywordSearch(ctx, remote, "auth", nil)
	if len(kw.Hits) != 1 {
		t.Fatalf("keyword RPC: %+v", kw)
	}
	got, err := search.Symbols(ctx, symbolReader(cfg), search.SymbolRequest{Method: "callers", Name: "Run"})
	if err != nil || len(got.Results) != 1 {
		t.Fatalf("remote %+v %v", got, err)
	}
	o.Close()
	got, err = search.Symbols(ctx, symbolReader(cfg), search.SymbolRequest{Method: "callers", Name: "Run"})
	if err != nil || len(got.Results) != 1 || got.Generation != 3 {
		t.Fatalf("direct %+v %v", got, err)
	}
	for _, method := range []string{"find_symbol", "refs", "callers", "impls"} {
		cmd, _, err := rootCmd.Find([]string{method})
		if err != nil || cmd.Name() != method {
			t.Fatalf("missing CLI %s: %v", method, err)
		}
	}
}
