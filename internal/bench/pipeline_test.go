package bench

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func BenchmarkFullSync(b *testing.B) {
	b.ReportAllocs()
	b.StopTimer()
	for i := 0; i < b.N; i++ {
		f := newFixture(b, fixtureOptions(0))
		b.StartTimer()
		err := f.sync(true)
		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(float64(len(f.repo.Sources)+9), "files/op")
	}
}

func BenchmarkIncrementalSync(b *testing.B) {
	for _, count := range []int{1, 20, 200} {
		b.Run(fmt.Sprintf("Files%d", count), func(b *testing.B) {
			b.StopTimer()
			f := newFixture(b, fixtureOptions(count+9))
			if err := f.sync(false); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if err := editFiles(f.repo.Dir, f.repo.Sources[:count], i); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				err := f.sync(false)
				b.StopTimer()
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(count), "files_changed/op")
		})
	}
}

func BenchmarkNewBranch(b *testing.B) {
	for _, tc := range []struct {
		name  string
		paths int
	}{{"P50_140Paths", 140}, {"P90_1800Paths", 1800}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.StopTimer()
			warnings := 0
			for i := 0; i < b.N; i++ {
				changes := synthrepo.MixedChanges(tc.paths)
				opts := fixtureOptions(changes.Edits + changes.Deletes + changes.Renames + 9)
				opts.Branches, opts.DiffSizes = 2, []int{tc.paths}
				f := newFixture(b, opts)
				if err := f.sync(false); err != nil {
					b.Fatal(err)
				}
				if err := git(f.repo.Dir, "checkout", "-q", f.repo.Branches[1]); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				err := f.sync(false)
				b.StopTimer()
				if err != nil {
					b.Fatal(err)
				}
				warnings += f.edgeWarnings
			}
			b.ReportMetric(float64(tc.paths), "diff_paths/op")
			b.ReportMetric(float64(warnings)/float64(b.N), "fallback_edge_warnings/op")
		})
	}
}

// Until layers exist this measures main advancing with live materialized
// branch scopes. Keeping the workload makes the later pinning cost comparable.
func BenchmarkMainAdvance(b *testing.B) {
	live := envInt(b, "CE_BENCH_LIVE_BRANCHES", 3)
	for _, count := range []int{0, live} {
		b.Run(fmt.Sprintf("LiveBranches%d", count), func(b *testing.B) {
			b.ReportAllocs()
			b.StopTimer()
			warnings := 0
			for i := 0; i < b.N; i++ {
				opts := fixtureOptions(29)
				opts.Branches = count + 1
				f := newFixture(b, opts)
				if err := f.sync(false); err != nil {
					b.Fatal(err)
				}
				for _, branch := range f.repo.Branches[1:] {
					if err := git(f.repo.Dir, "checkout", "-q", branch); err != nil {
						b.Fatal(err)
					}
					if err := f.sync(false); err != nil {
						b.Fatal(err)
					}
				}
				if err := git(f.repo.Dir, "checkout", "-q", "main"); err != nil {
					b.Fatal(err)
				}
				if err := editFiles(f.repo.Dir, f.repo.Sources[:20], i); err != nil {
					b.Fatal(err)
				}
				if err := git(f.repo.Dir, "add", "-A"); err != nil {
					b.Fatal(err)
				}
				if err := git(f.repo.Dir, "commit", "-q", "-m", "main advances twenty files"); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				err := f.sync(false)
				b.StopTimer()
				if err != nil {
					b.Fatal(err)
				}
				warnings += f.edgeWarnings
			}
			b.ReportMetric(float64(count), "live_branches")
			b.ReportMetric(float64(warnings)/float64(b.N), "fallback_edge_warnings/op")
			b.ReportMetric(20, "files_changed/op")
		})
	}
}

func primedSnapshot(b *testing.B) *snapshot {
	b.Helper()
	f := newFixture(b, fixtureOptions(0))
	if err := f.sync(false); err != nil {
		b.Fatal(err)
	}
	s := openSnapshot(b, f)
	if err := checkSearch(s); err != nil {
		b.Fatal(err)
	}
	return s
}

func BenchmarkKeywordSearch(b *testing.B) {
	s := primedSnapshot(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(search.KeywordSearch(context.Background(), s.graph, "helper").Hits) == 0 {
			b.Fatal("empty keyword search")
		}
	}
}

func BenchmarkHybridSearch(b *testing.B) {
	s := primedSnapshot(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := search.Hybrid(context.Background(), s.graph, s.vectors, "helper", search.HybridOptions{Limit: 15})
		if err != nil {
			b.Fatal(err)
		}
		if res.VectorErr != nil {
			b.Fatal(res.VectorErr)
		}
		if len(res.Results) == 0 {
			b.Fatal("empty hybrid search")
		}
	}
}

func BenchmarkLinker(b *testing.B) {
	s := primedSnapshot(b)
	lnk := linker.NewLinker(s.graph, nil, quiet, false)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := lnk.RunAll(context.Background()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVectorReconcile(b *testing.B) {
	for _, churn := range []int{0, 20} {
		b.Run(fmt.Sprintf("Churn%d", churn), func(b *testing.B) {
			s := primedSnapshot(b)
			ctx := context.Background()
			nodes, err := s.graph.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFunction})
			if err != nil {
				b.Fatal(err)
			}
			if len(nodes) < churn {
				b.Fatal("insufficient functions for reconcile workload")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				for j := 0; j < churn; j++ {
					if err := s.graph.DeleteNode(ctx, nodes[j].ID); err != nil {
						b.Fatal(err)
					}
					copy := *nodes[j]
					copy.ID = fmt.Sprintf("bench-reconcile-%d-%d", i, j)
					copy.DocComment = fmt.Sprintf("helper replacement %d", i)
					if err := s.graph.AddNode(ctx, &copy); err != nil {
						b.Fatal(err)
					}
					nodes[j] = &copy
				}
				b.StartTimer()
				added, removed, err := s.vectors.Reconcile(ctx, 0)
				if err != nil {
					b.Fatal(err)
				}
				if err := s.vectors.Save(); err != nil {
					b.Fatal(err)
				}
				if churn > 0 && (added == 0 || removed == 0) {
					b.Fatalf("reconcile skipped churn: added=%d removed=%d", added, removed)
				}
			}
			b.ReportMetric(float64(churn), "nodes_replaced/op")
		})
	}
}

// No daemon exists yet: measure persisted index reopening and its first query.
func BenchmarkReopenIndex(b *testing.B) {
	f := newFixture(b, fixtureOptions(0))
	if err := f.sync(false); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g, err := embedded.NewReadOnlyBranchStore(filepath.Join(f.cfg.ConfigDir, "graph.db"), "main", []string{"main"})
		if err != nil {
			b.Fatal(err)
		}
		vs, err := vectorstore.NewReadOnly(g, fakeEmbedder{}, "main", filepath.Join(f.cfg.ConfigDir, "vec.idx"), filepath.Join(f.cfg.ConfigDir, "vec.db"))
		if err != nil {
			_ = g.Close()
			b.Fatal(err)
		}
		loaded, loadErr := vs.Load()
		queryErr := checkSearch(&snapshot{graph: g, vectors: vs})
		vecErr, graphErr := vs.Close(), g.Close()
		if !loaded || loadErr != nil || queryErr != nil || vecErr != nil || graphErr != nil {
			b.Fatalf("reopen: loaded=%v load=%v query=%v close=%v/%v", loaded, loadErr, queryErr, vecErr, graphErr)
		}
	}
}
