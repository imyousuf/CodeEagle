package layers_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	daemonlayers "github.com/imyousuf/CodeEagle/internal/daemon/layers"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestConcurrentColdLayerBuildOnce(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	backend := s.LayerStorage()
	store := layers.NewStore(backend)
	f := layers.File{Blob: "blob", ParserVersion: "test", ConfigHash: "cfg"}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"a.go": f}}
	if err := backend.Cache().Put(ctx, layers.CacheKey(m.Metadata, "a.go", f), &parsecache.Entry{FilePath: "a.go", Nodes: []*graph.Node{{ID: "a", Name: "Alpha", Type: graph.NodeFunction, FilePath: "a.go"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	cache := daemonlayers.New(store, backend.Cache(), 4)
	var builds atomic.Int32
	ctx = layers.WithIndexBuildObserver(ctx, func(string) { builds.Add(1) })
	start := make(chan struct{})
	var wg sync.WaitGroup
	for j := 0; j < 16; j++ {
		wg.Go(func() {
			<-start
			index, err := cache.Get(ctx, "feature")
			if err != nil {
				t.Error(err)
				return
			}
			if len(index.Lookup("name", "Alpha", nil)) != 1 {
				t.Error("missing indexed candidate")
			}
		})
	}
	close(start)
	wg.Wait()
	if builds.Load() != 1 {
		t.Fatalf("built one generation %d times", builds.Load())
	}
}
