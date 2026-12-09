package cli

import (
	"context"
	"hash/fnv"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"unicode"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon/postings"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

// Same corpus, query, dimensions and bag-of-words embedding as internal/bench.
// Both modes run against one primed graph, with startup outside the timer.
const postingsBenchProvider = "postings-offline-bow32"

type postingsEmbedder struct{}

func (postingsEmbedder) Dimensions() int   { return 32 }
func (postingsEmbedder) Name() string      { return postingsBenchProvider }
func (postingsEmbedder) ModelName() string { return "bow32-v1" }
func (postingsEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, s := range texts {
		out[i] = postingsVector(s)
	}
	return out, nil
}
func (postingsEmbedder) EmbedQuery(_ context.Context, s string) ([]float32, error) {
	return postingsVector(s), nil
}
func postingsVector(text string) []float32 {
	vec := make([]float32, 32)
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		h := fnv.New32a()
		_, _ = h.Write([]byte(word))
		vec[h.Sum32()%32]++
	}
	var sum float64
	for _, x := range vec {
		sum += float64(x * x)
	}
	if sum == 0 {
		vec[0] = 1
		return vec
	}
	for i := range vec {
		vec[i] /= float32(math.Sqrt(sum))
	}
	return vec
}

func benchmarkPostings(b *testing.B, hybrid bool, resident bool) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git missing")
	}
	b.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	b.Setenv("CODEEAGLE_TIMINGS_JSON", "")
	ctx := context.Background()
	root := b.TempDir()
	files, packages := 256, 6
	if resident {
		files, packages = 5000, 120
	}
	repo, err := synthrepo.Generate(ctx, filepath.Join(root, "fixture"), synthrepo.Options{Seed: 42, Files: files, Packages: packages, History: 3})
	if err != nil {
		b.Fatal(err)
	}
	embedding.RegisterProvider(postingsBenchProvider, func(embedding.Config) (embedding.Provider, error) { return postingsEmbedder{}, nil })
	docs.RegisterProvider(postingsBenchProvider, func(docs.Config) (docs.Provider, error) { return nil, nil })
	cfg := &config.Config{ConfigDir: root, Repositories: []config.RepositoryConfig{{Path: repo.Dir}}}
	cfg.Watch.Exclude = []string{".git", "**/.git/**"}
	cfg.Docs.Provider = postingsBenchProvider
	cfg.Agents.EmbeddingProvider = postingsBenchProvider
	cfg.Agents.EmbeddingModel = "bow32-v1"
	disabled := false
	cfg.Relations.Enabled = &disabled
	quiet := func(string, ...any) {}
	if err := RunSync(ctx, cfg, []string{repo.Dir}, false, false, quiet, quiet); err != nil {
		b.Fatal(err)
	}
	s, branch, err := embedded.OpenReadWrite(cfg, []string{repo.Dir}, "")
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	vs, err := vectorstore.New(s, postingsEmbedder{}, branch, filepath.Join(root, "vec.idx"), filepath.Join(root, "vec.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer vs.Close()
	if loaded, err := vs.Load(); err != nil || !loaded {
		b.Fatalf("vectors %v %v", loaded, err)
	}
	if resident {
		measurePostingsResident(b, s)
		return
	}
	idx, err := postings.New(ctx, s)
	if err != nil {
		b.Fatal(err)
	}
	defer idx.Close()
	for _, mode := range []string{"Scan", "Postings"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for j := 0; j < b.N; j++ {
				err := s.Snapshot(ctx, func(ctx context.Context) error {
					if mode == "Postings" {
						ctx = kitsearch.WithCandidates(ctx, idx.Candidates)
					}
					if hybrid {
						r, err := search.Hybrid(ctx, s, vs, "helper", search.HybridOptions{Limit: 15})
						if err != nil {
							return err
						}
						if r.VectorErr != nil {
							return r.VectorErr
						}
						if len(r.Results) == 0 {
							b.Fatal("empty hybrid")
						}
					} else if len(search.KeywordSearch(ctx, s, "helper").Hits) == 0 {
						b.Fatal("empty keyword")
					}
					return nil
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
func BenchmarkKeywordSearch(b *testing.B)    { benchmarkPostings(b, false, false) }
func BenchmarkHybridSearch(b *testing.B)     { benchmarkPostings(b, true, false) }
func BenchmarkPostingsResident(b *testing.B) { benchmarkPostings(b, false, true) }

// Test-only reconstruction of the previous representation, including its
// postings and sorted vocabulary. Full nodes are decoded fresh from Badger;
// no input slice remains live during either retained-heap measurement.
type legacyResidentScope struct {
	nodes           map[string]*graph.Node
	words, packages map[string]map[string]bool
	vocabulary      []string
}

func legacyResident(ctx context.Context, s *embedded.BranchStore) (*legacyResidentScope, error) {
	nodes, err := s.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil {
		return nil, err
	}
	p := &legacyResidentScope{nodes: map[string]*graph.Node{}, words: map[string]map[string]bool{}, packages: map[string]map[string]bool{}}
	add := func(m map[string]map[string]bool, k, id string) {
		if m[k] == nil {
			m[k] = map[string]bool{}
		}
		m[k][id] = true
	}
	for _, n := range nodes {
		p.nodes[n.ID] = n
		for _, word := range search.Tokenize(n.Name) {
			add(p.words, word, n.ID)
		}
		add(p.packages, n.Package, n.ID)
	}
	for word := range p.words {
		p.vocabulary = append(p.vocabulary, word)
	}
	sort.Strings(p.vocabulary)
	return p, nil
}
func measurePostingsResident(b *testing.B, s *embedded.BranchStore) {
	b.Helper()
	b.StopTimer()
	ctx := context.Background()
	count := func() int {
		nodes, err := s.QueryNodes(ctx, graph.NodeFilter{})
		if err != nil {
			b.Fatal(err)
		}
		return len(nodes)
	}()
	for _, mode := range []string{"FullNodes", "Compact"} {
		runtime.GC()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		var held any
		var stop func()
		if mode == "FullNodes" {
			p, err := legacyResident(ctx, s)
			if err != nil {
				b.Fatal(err)
			}
			held = p
			stop = func() {}
		} else {
			p, err := postings.New(ctx, s)
			if err != nil {
				b.Fatal(err)
			}
			held = p
			stop = p.Close
		}
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&after)
		delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
		b.ReportMetric(float64(delta)/float64(count), mode+"-resident-B/node")
		b.Logf("%s: %d nodes, %d retained heap bytes, %.1f B/node", mode, count, delta, float64(delta)/float64(count))
		runtime.KeepAlive(held)
		stop()
		held = nil
		runtime.GC()
	}
}
