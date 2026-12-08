package layers

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"sync"
	"sync/atomic"
	"testing"
)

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
