package layers

import (
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestEdgesClonePreservesOwnersAndIsolation(t *testing.T) {
	original := NewEdges([]*graph.Edge{{ID: "e", SourceID: "a", TargetID: "b", Properties: map[string]string{"graph_source": "old"}}}, map[string]bool{"empty.go": true})
	copy := original.CloneWith(func(e *graph.Edge) { e.Properties["graph_source"] = "new" })
	if !copy.Replaces("empty.go") || len(copy.Query("b", "")) != 1 {
		t.Fatal("clone lost owners or adjacency")
	}
	paths := copy.ReplacedPaths()
	if len(paths) != 1 || paths[0] != "empty.go" {
		t.Fatalf("replaced paths %v", paths)
	}
	paths[0] = "mutated"
	if !copy.Replaces("empty.go") {
		t.Fatal("path enumeration aliases owners")
	}
	if original.Query("a", "")[0].Properties["graph_source"] != "old" {
		t.Fatal("retag mutated original")
	}
	copy.Query("a", "")[0].Properties["graph_source"] = "mutated"
	if copy.Query("a", "")[0].Properties["graph_source"] != "new" {
		t.Fatal("query aliases cache")
	}
	if !NewEdges(nil, map[string]bool{"empty.go": true}).CloneWith(nil).Replaces("empty.go") {
		t.Fatal("zero-edge owner lost")
	}
	if NewEdges(nil, nil).CloneWith(nil).Replaces("empty.go") {
		t.Fatal("empty owner set changed")
	}
}

func TestEdgeCacheLRUBounds(t *testing.T) {
	ctx := context.Background()
	cache := EdgeCache{MaxEntries: 2, MaxBytes: 1 << 20}
	build := func() (*Edges, error) { return NewEdges(nil, map[string]bool{"empty.go": true}), nil }
	get := func(k string) {
		t.Helper()
		if _, err := cache.Get(ctx, k, build); err != nil {
			t.Fatal(err)
		}
	}
	get("a")
	get("b")
	get("a")
	get("c")
	if len(cache.values) != 2 || cache.values["b"] != nil || cache.values["a"] == nil {
		t.Fatal("not LRU")
	}
	small, _ := build()
	byBytes := EdgeCache{MaxBytes: 2 * (small.bytes + 129)}
	for _, key := range []string{"a", "b", "c"} {
		if _, err := byBytes.Get(ctx, key, build); err != nil {
			t.Fatal(err)
		}
	}
	if byBytes.bytes > byBytes.MaxBytes || len(byBytes.values) != 2 || byBytes.values["a"] != nil {
		t.Fatal("byte bound not enforced")
	}
	prior := byBytes.bytes
	if _, err := byBytes.Get(ctx, "huge", func() (*Edges, error) {
		return NewEdges(nil, map[string]bool{strings.Repeat("x", int(byBytes.MaxBytes)+1): true}), nil
	}); err != nil {
		t.Fatal(err)
	}
	if byBytes.bytes != prior || len(byBytes.values) != 2 {
		t.Fatal("uncached oversized value evicted working set")
	}
	tiny := EdgeCache{MaxBytes: 1}
	for i := 0; i < 3; i++ {
		if _, err := tiny.Get(ctx, fmt.Sprint(i), build); err != nil {
			t.Fatal(err)
		}
	}
	if tiny.bytes > tiny.MaxBytes || len(tiny.values) != 0 {
		t.Fatal("oversized values cached")
	}
}

func TestEdgeCacheCoalescesAndSeparatesGenerations(t *testing.T) {
	var cache EdgeCache
	var builds atomic.Int32
	start := make(chan struct{})
	build := func() (*Edges, error) {
		builds.Add(1)
		<-start
		return NewEdges([]*graph.Edge{{ID: "edge", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls}}, map[string]bool{"a.go": true}), nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Go(func() {
			e, err := cache.Get(context.Background(), "main:1/layer:1", build)
			if err != nil || len(e.Query("b", graph.EdgeCalls)) != 1 {
				t.Errorf("edges %v %v", e, err)
			}
		})
	}
	close(start)
	wg.Wait()
	if builds.Load() != 1 {
		t.Fatalf("resolved %d times", builds.Load())
	}
	if _, err := cache.Get(context.Background(), "main:2/layer:1", build); err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 2 {
		t.Fatal("main generation did not invalidate")
	}
	if _, err := cache.Get(context.Background(), "main:2/layer:2", build); err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 3 {
		t.Fatal("layer generation did not invalidate")
	}
}
