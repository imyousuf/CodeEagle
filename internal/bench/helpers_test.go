package bench

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/imyousuf/CodeEagle/internal/cli"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
)

const offlineProvider = "bench-offline-bow32"

func init() {
	embedding.RegisterProvider(offlineProvider, func(embedding.Config) (embedding.Provider, error) { return fakeEmbedder{}, nil })
	// An explicit nil docs provider bypasses auto-detection entirely.
	docs.RegisterProvider(offlineProvider, func(docs.Config) (docs.Provider, error) { return nil, nil })
}

type fakeEmbedder struct{}

func (fakeEmbedder) Dimensions() int   { return 32 }
func (fakeEmbedder) Name() string      { return offlineProvider }
func (fakeEmbedder) ModelName() string { return "bow32-v1" }
func (fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := make([][]float32, len(texts))
	for i, text := range texts {
		result[i] = embed(text)
	}
	return result, nil
}
func (fakeEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return embed(text), nil
}
func embed(text string) []float32 {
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

type fixture struct {
	repo         *synthrepo.Repo
	cfg          *config.Config
	edgeWarnings int // last sync's known main-fallback date-edge warnings
}

func fixtureOptions(minFiles int) synthrepo.Options {
	return synthrepo.Options{Seed: 42, Files: max(256, minFiles), Packages: 6, History: 3, NonCodeFiles: 4}
}

func envInt(tb testing.TB, key string, fallback int) int {
	tb.Helper()
	s := os.Getenv(key)
	if s == "" {
		return fallback
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		tb.Fatalf("%s must be a positive integer", key)
	}
	return n
}

func newFixture(tb testing.TB, opts synthrepo.Options) *fixture {
	tb.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		tb.Skipf("git unavailable: %v", err)
	}
	// RunSync's git helpers inherit the environment, unlike synthrepo's own
	// commands. Isolate them from a caller's repository/credentials/config.
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			tb.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				tb.Fatal(err)
			}
		}
	}
	tb.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	tb.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	tb.Setenv("CODEEAGLE_TIMINGS_JSON", "")
	opts.Files = max(opts.Files, envInt(tb, "CE_BENCH_FILES", opts.Files))
	root := tb.TempDir()
	repo, err := synthrepo.Generate(context.Background(), filepath.Join(root, "fixture"), opts)
	if err != nil {
		tb.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "index"), 0o755); err != nil {
		tb.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: filepath.Join(root, "index")}
	cfg.Repositories = []config.RepositoryConfig{{Path: repo.Dir}}
	cfg.Watch.Exclude = []string{".git", "**/.git/**"}
	cfg.Agents.EmbeddingProvider = offlineProvider
	cfg.Agents.EmbeddingModel = "bow32-v1"
	cfg.Docs.Provider = offlineProvider
	cfg.Queue.MaxWorkers = 1
	disabled := false
	cfg.Relations.Enabled = &disabled
	return &fixture{repo: repo, cfg: cfg}
}

func quiet(string, ...any) {}

func (f *fixture) sync(full bool) error {
	var mu sync.Mutex
	var failures []string
	edgeWarnings := 0
	warn := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		message := fmt.Sprintf(format, args...)
		// Current branch writes try to delete main-fallback date edges from
		// the branch scope. Count this known nonfatal defect as a metric.
		if strings.HasPrefix(message, "Warning: delete UpdatedOn edges for ") && strings.Contains(message, "Key not found") {
			edgeWarnings++
			return
		}
		failures = append(failures, message)
	}
	log := func(format string, args ...any) {
		if strings.HasPrefix(format, "  Errors:") || strings.HasPrefix(format, "Warning:") {
			warn(format, args...)
		}
	}
	if err := cli.RunSync(context.Background(), f.cfg, []string{f.repo.Dir}, full, false, log, warn); err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	f.edgeWarnings = edgeWarnings
	if len(failures) != 0 {
		return fmt.Errorf("sync diagnostics: %s", strings.Join(failures, "; "))
	}
	return nil
}

// Only fixture-owned Git data is mutated, never this checkout's metadata.
func git(dir string, args ...string) error {
	flags := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "commit.gpgsign=false", "-c", "user.name=Bench", "-c", "user.email=bench@example.invalid"}
	cmd := exec.Command("git", append(flags, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %v: %w: %s", args, err, out)
	}
	return nil
}

func editFiles(dir string, paths []string, iteration int) error {
	for _, path := range paths {
		prefix := "//"
		if strings.HasSuffix(path, ".py") {
			prefix = "#"
		}
		file, err := os.OpenFile(filepath.Join(dir, path), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, writeErr := fmt.Fprintf(file, "%s bench edit %d\n", prefix, iteration)
		closeErr := file.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

type snapshot struct {
	graph   *embedded.BranchStore
	vectors *vectorstore.VectorStore
}

func openSnapshot(tb testing.TB, f *fixture) *snapshot {
	tb.Helper()
	g, branch, err := embedded.OpenReadWrite(f.cfg, []string{f.repo.Dir}, "")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := g.Close(); err != nil {
			tb.Error(err)
		}
	})
	vs, err := vectorstore.New(g, fakeEmbedder{}, branch, filepath.Join(f.cfg.ConfigDir, "vec.idx"), filepath.Join(f.cfg.ConfigDir, "vec.db"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := vs.Close(); err != nil {
			tb.Error(err)
		}
	})
	loaded, err := vs.Load()
	if err != nil || !loaded {
		tb.Fatalf("load vectors: loaded=%v err=%v", loaded, err)
	}
	return &snapshot{graph: g, vectors: vs}
}

func checkSearch(s *snapshot) error {
	ctx := context.Background()
	if len(search.KeywordSearch(ctx, s.graph, "helper").Hits) == 0 {
		return fmt.Errorf("empty keyword results")
	}
	res, err := search.Hybrid(ctx, s.graph, s.vectors, "helper", search.HybridOptions{Limit: 10})
	if err != nil {
		return err
	}
	if res.VectorErr != nil {
		return res.VectorErr
	}
	if len(res.Results) == 0 {
		return fmt.Errorf("empty hybrid results")
	}
	return nil
}
