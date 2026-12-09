package bench

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/generic"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
	"github.com/imyousuf/CodeEagle/internal/parser/markdown"
	"github.com/imyousuf/CodeEagle/internal/parser/python"
	"github.com/imyousuf/CodeEagle/internal/parser/typescript"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/watcher"
)

type view struct {
	dir, state, scope, source string
	graph                     *embedded.BranchStore
	indexer                   *indexer.Indexer
	writer                    *sync.Mutex
}

func coreViews(b *testing.B, f *fixture) []view {
	b.Helper()
	store, _, err := embedded.OpenReadWrite(f.cfg, []string{f.repo.Dir}, "")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := store.Close(); err != nil {
			b.Error(err)
		}
	})
	views := make([]view, len(f.repo.Worktrees))
	writer := &sync.Mutex{}
	for i, dir := range f.repo.Worktrees {
		scope := fmt.Sprintf("bench-view-%d", i)
		g := store.View(scope, []string{scope, "main"})
		registry := parser.NewRegistry()
		registry.Register(golang.NewParser())
		registry.Register(python.NewParser())
		registry.Register(typescript.NewParser())
		registry.Register(markdown.NewParser())
		registry.Register(manifest.NewParser())
		registry.SetFallback(generic.NewGenericParser(nil, nil, nil, 0))
		idx := indexer.NewIndexer(indexer.IndexerConfig{
			GraphStore: g, LayerStore: g, ParserRegistry: registry, Logger: quiet,
			RepoRoots: []string{dir}, NonGitRoots: map[string]bool{dir: !indexer.IsGitRepo(dir)},
			WatcherConfig: &watcher.WatcherConfig{Paths: []string{dir}, ExcludePatterns: f.cfg.Watch.Exclude},
		})
		state := filepath.Join(f.cfg.ConfigDir, scope)
		if err := os.Mkdir(state, 0o755); err != nil {
			b.Fatal(err)
		}
		v := view{dir: dir, state: state, scope: scope, graph: g, indexer: idx, writer: writer}
		for _, path := range f.repo.Sources {
			if _, err := os.Stat(filepath.Join(dir, path)); err == nil {
				v.source = path
				break
			}
		}
		if v.source == "" {
			b.Fatal("worktree has no source file")
		}
		if err := v.sync(); err != nil {
			b.Fatal(err)
		}
		views[i] = v
	}
	return views
}

func (v view) sync() error {
	v.writer.Lock()
	defer v.writer.Unlock()
	return indexer.SyncFiles(context.Background(), v.indexer, []string{v.dir}, v.state, false, v.scope)
}

func (v view) read() (*embedded.BranchStore, error) {
	branch, reads, err := gitutil.ResolveReadBranches([]string{v.dir})
	if err != nil {
		return nil, err
	}
	return v.graph.View(branch, reads).WithDirtyLayers(context.Background(), []string{v.dir})
}

// These are core concurrency baselines over one Badger handle, not daemon or
// CLI lock benchmarks. Each worker has its own indexer, scope and sync state.
func BenchmarkConcurrentSavesAndQueries(b *testing.B) { concurrentWorkload(b, false) }
func BenchmarkCheckoutStorm(b *testing.B)             { concurrentWorkload(b, true) }

func concurrentWorkload(b *testing.B, checkout bool) {
	b.StopTimer()
	opts := fixtureOptions(0)
	workers := envInt(b, "CE_BENCH_WORKTREES", 4)
	opts.Branches, opts.Worktrees = workers+1, workers
	if workers > 1 {
		opts.Detached = envInt(b, "CE_BENCH_DETACHED", 1)
	}
	f := newFixture(b, opts)
	views := coreViews(b, f)
	type event struct {
		save     bool
		duration time.Duration
		err      error
	}
	var saves, queries []float64
	b.ReportAllocs()
	b.ResetTimer()
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		start := make(chan struct{})
		events := make(chan event, len(views)*5)
		var wg sync.WaitGroup
		for j, v := range views {
			wg.Add(2)
			go func(j int, v view) {
				defer wg.Done()
				<-start
				began := time.Now()
				var err error
				if checkout {
					err = git(v.dir, "checkout", "-q", "--detach", f.repo.Branches[(i+j+1)%len(f.repo.Branches)])
				} else {
					err = editFiles(v.dir, []string{v.source}, i)
				}
				if err == nil {
					err = v.sync()
				}
				events <- event{save: true, duration: time.Since(began), err: err}
			}(j, v)
			go func(v view) {
				defer wg.Done()
				<-start
				for k := 0; k < 4; k++ {
					began := time.Now()
					// Stats supplies an error-returning read alongside keyword
					// search (whose API intentionally has no error return).
					g, err := v.read()
					if err == nil {
						err = g.Snapshot(context.Background(), func(ctx context.Context) error {
							if _, e := g.Stats(ctx); e != nil {
								return e
							}
							if hits := search.KeywordSearch(ctx, g, "helper"); len(hits.Hits) == 0 {
								return fmt.Errorf("empty concurrent keyword query")
							}
							return nil
						})
					}
					events <- event{duration: time.Since(began), err: err}
				}
			}(v)
		}
		close(start)
		wg.Wait()
		close(events)
		b.StopTimer()
		for e := range events {
			if e.err != nil {
				b.Fatal(e.err)
			}
			if e.save {
				saves = append(saves, float64(e.duration.Nanoseconds()))
			} else {
				queries = append(queries, float64(e.duration.Nanoseconds()))
			}
		}
		// Indexer can collect per-file failures without returning an error.
		for _, v := range views {
			if errors := v.indexer.Stats().Errors; len(errors) != 0 {
				b.Fatalf("index errors: %v", errors)
			}
		}
		b.StartTimer()
	}
	b.StopTimer()
	b.ReportMetric(float64(len(views)), "worktrees")
	b.ReportMetric(float64(len(views)*4), "queries/op")
	b.ReportMetric(percentile95(saves), "save_p95_ns")
	b.ReportMetric(percentile95(queries), "query_p95_ns")
}

func percentile95(samples []float64) float64 {
	slices.Sort(samples)
	if len(samples) == 0 {
		return 0
	}
	return samples[(95*len(samples)+99)/100-1]
}
