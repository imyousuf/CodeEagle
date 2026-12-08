package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/watcher"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestStartNeverAutoSummarizes(t *testing.T) {
	store, client := setupSummarizerTest(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idx := NewIndexer(IndexerConfig{GraphStore: store, ParserRegistry: registry,
		RepoRoots: []string{root}, WatcherConfig: &watcher.WatcherConfig{Paths: []string{root}},
		LLMClient: client, AutoSummarize: true, Logger: func(string, ...any) {},
		PostIndexHook: func(context.Context) error { cancel(); return nil },
	})
	if err := idx.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != 0 {
		t.Fatalf("Start made %d chat calls", len(client.calls))
	}
}

func TestExplicitSummarizationOnlyCallsServices(t *testing.T) {
	store, client := setupSummarizerTest(t)
	ctx := context.Background()
	if err := store.AddNode(ctx, &graph.Node{ID: "fn", Type: graph.NodeFunction, Name: "Hello", FilePath: "svc/main.go"}); err != nil {
		t.Fatal(err)
	}
	idx := NewIndexer(IndexerConfig{GraphStore: store, LLMClient: client, AutoSummarize: true, Logger: func(string, ...any) {}})
	idx.runSummarization(ctx, nil)
	if len(client.calls) != 1 {
		t.Fatalf("want one service summary, got %d chat calls", len(client.calls))
	}
}

func TestServiceSummaryFreshnessAndForce(t *testing.T) {
	store, client := setupSummarizerTest(t)
	s := NewSummarizer(client, store, nil, false)
	nodes := []*graph.Node{{ID: "fn", Type: graph.NodeFunction, Name: "Hello", FilePath: "svc/main.go"}}
	ctx := context.Background()
	if err := s.RefreshService(ctx, "svc", nodes, false); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshService(ctx, "svc", nodes, false); err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != 1 {
		t.Fatal("unchanged service was regenerated")
	}
	nodes[0].DocComment = "Changed public documentation"
	if err := s.RefreshService(ctx, "svc", nodes, false); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshService(ctx, "svc", nodes, true); err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != 3 {
		t.Fatalf("changed/forced refresh calls=%d", len(client.calls))
	}
}

func TestWatchEventsQueueWithoutRunningGlobalHookOrModels(t *testing.T) {
	store, client := setupSummarizerTest(t)
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	if err := os.WriteFile(path, []byte("package main\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	changes, initial := 0, 0
	idx := NewIndexer(IndexerConfig{GraphStore: store, ParserRegistry: registry, RepoRoots: []string{root}, LLMClient: client, AutoSummarize: true,
		PostIndexHook: func(context.Context) error { initial++; return nil }, PostChangeHook: func(context.Context) error { changes++; return nil }, Logger: func(string, ...any) {}})
	idx.handleEvent(context.Background(), watcher.Event{Path: path, Op: watcher.Write})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	idx.handleEvent(context.Background(), watcher.Event{Path: path, Op: watcher.Remove})
	if changes != 2 || initial != 0 || len(client.calls) != 0 {
		t.Fatalf("changes=%d initial=%d model calls=%d", changes, initial, len(client.calls))
	}
}

func TestSummaryDigestIgnoresGeneratedAndBookkeepingNodes(t *testing.T) {
	source := &graph.Node{ID: "fn", Type: graph.NodeFunction, Name: "Hello", FilePath: "svc/main.go"}
	base := SummaryDigest([]*graph.Node{source})
	extra := []*graph.Node{source, {ID: "calendar", Name: "2026"}, {ID: "summary", FilePath: "svc/summary", DocComment: "generated prose", Properties: map[string]string{"generated": "true"}}}
	if got := SummaryDigest(extra); got != base {
		t.Fatalf("bookkeeping changed digest: %s != %s", got, base)
	}
}
