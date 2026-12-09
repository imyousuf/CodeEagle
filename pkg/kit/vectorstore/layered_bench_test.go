package vectorstore

import (
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
	"sort"
	"testing"
	"time"
)

// These dimensions are used by common local and hosted code embedders. The
// measurement includes merge, top-k selection, snapshot-style point joins and
// text-hash validation, but excludes provider/network latency.
func BenchmarkLayerExactP90(b *testing.B) {
	for _, dims := range []int{768, 1536} {
		for _, count := range []int{20000, 40000} {
			b.Run(fmt.Sprintf("Chunks%d/Dimensions%d", count, dims), func(b *testing.B) {
				ctx := context.Background()
				g := memstore.New()
				e := &mockEmbedder{dims: dims}
				vs := New(g, e, NewMemoryPersistence(), WithEmbeddable(graph.NodeFunction), WithEmbedText(testText, 1))
				defer vs.Close()
				identity, _ := vs.cacheIdentity()
				segment := &ExactSegment{identity: identity, dimensions: dims}
				owners := map[string]int{}
				for i := 0; i < count; i++ {
					id := fmt.Sprint(i)
					path := fmt.Sprintf("pkg/%d.go", i/20)
					n := &graph.Node{ID: id, Name: id, Type: graph.NodeFunction, FilePath: path, DocComment: "public surface"}
					if err := g.AddNode(ctx, n); err != nil {
						b.Fatal(err)
					}
					v := make([]float32, dims)
					for j := range v {
						v[j] = float32((i+j)%31-15) / 16
					}
					segment.chunks = append(segment.chunks, segmentChunk{id: id, path: path, index: 0, text: testText(n), hash: textHash(testText(n)), vector: v, norm: norm(v)})
					owners[path] = 0
				}
				var times []int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					start := time.Now()
					hits, _, err := vs.SearchLayered(ctx, "query", 20, g, []*ExactSegment{segment}, owners)
					times = append(times, time.Since(start).Nanoseconds())
					if err != nil || len(hits) != 20 {
						b.Fatalf("hits %d %v", len(hits), err)
					}
				}
				b.StopTimer()
				sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
				b.ReportMetric(float64(times[(len(times)*95+99)/100-1]), "p95_ns")
				b.ReportMetric(float64(count), "chunks/op")
			})
		}
	}
}
