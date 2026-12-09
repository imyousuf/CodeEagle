package linker_test

import (
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/cli"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"hash/fnv"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
)

const timingProvider = "linker-timing-bow32"

type timingEmbedder struct{}

func (timingEmbedder) Name() string      { return timingProvider }
func (timingEmbedder) ModelName() string { return "bow32-v1" }
func (timingEmbedder) Dimensions() int   { return 32 }
func (timingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, s := range texts {
		out[i], _ = timingEmbedder{}.EmbedQuery(ctx, s)
	}
	return out, ctx.Err()
}
func (timingEmbedder) EmbedQuery(ctx context.Context, s string) ([]float32, error) {
	v := make([]float32, 32)
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		h := fnv.New32a()
		_, _ = h.Write([]byte(w))
		v[h.Sum32()%32]++
	}
	sum := float64(0)
	for _, x := range v {
		sum += float64(x * x)
	}
	if sum == 0 {
		v[0] = 1
	} else {
		for i := range v {
			v[i] /= float32(math.Sqrt(sum))
		}
	}
	return v, ctx.Err()
}

// BenchmarkSyncPhases matches the Phase 0 fixture and captures both --timings
// and the worker's JSON report without a network or model dependency.
func BenchmarkSyncPhases(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git unavailable")
	}
	embedding.RegisterProvider(timingProvider, func(embedding.Config) (embedding.Provider, error) { return timingEmbedder{}, nil })
	docs.RegisterProvider(timingProvider, func(docs.Config) (docs.Provider, error) { return nil, nil })
	for _, count := range []int{1, 20} {
		b.Run(fmt.Sprintf("Files%d", count), func(b *testing.B) {
			for _, entry := range os.Environ() {
				k, _, _ := strings.Cut(entry, "=")
				if strings.HasPrefix(k, "GIT_") {
					b.Setenv(k, "")
					if err := os.Unsetenv(k); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			b.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			b.Setenv("CODEEAGLE_TIMINGS_JSON", "1")
			root := b.TempDir()
			repo, err := synthrepo.Generate(context.Background(), filepath.Join(root, "fixture"), synthrepo.Options{Seed: 42, Files: 256, Packages: 6, History: 3})
			if err != nil {
				b.Fatal(err)
			}
			dir := filepath.Join(root, "index")
			if err := os.Mkdir(dir, 0755); err != nil {
				b.Fatal(err)
			}
			cfg := &config.Config{ConfigDir: dir}
			cfg.Repositories = []config.RepositoryConfig{{Path: repo.Dir}}
			cfg.Watch.Exclude = []string{".git", "**/.git/**"}
			cfg.Agents.EmbeddingProvider = timingProvider
			cfg.Agents.EmbeddingModel = "bow32-v1"
			cfg.Docs.Provider = timingProvider
			cfg.Queue.MaxWorkers = 1
			disabled := false
			cfg.Relations.Enabled = &disabled
			quiet := func(string, ...any) {}
			warn := func(f string, a ...any) { b.Errorf(f, a...) }
			if err := cli.RunSync(context.Background(), cfg, []string{repo.Dir}, true, false, quiet, warn); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				for _, path := range repo.Sources[:count] {
					prefix := "//"
					if strings.HasSuffix(path, ".py") {
						prefix = "#"
					}
					f, err := os.OpenFile(filepath.Join(repo.Dir, path), os.O_APPEND|os.O_WRONLY, 0)
					if err != nil {
						b.Fatal(err)
					}
					_, err = fmt.Fprintf(f, "%s bench edit %d\n", prefix, i)
					ce := f.Close()
					if err != nil || ce != nil {
						b.Fatalf("edit %v %v", err, ce)
					}
				}
				b.StartTimer()
				if err := cli.RunSync(context.Background(), cfg, []string{repo.Dir}, false, false, func(f string, a ...any) {
					if strings.HasPrefix(fmt.Sprintf(f, a...), "Phase") {
						b.Logf(f, a...)
					}
				}, warn, cli.WithTimings()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
