package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/cli"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
)

// buildGoOverlayRepo constructs a deterministic Git repository on top of
// synthrepo with ~260 Go files on main (interfaces, structs, methods, and
// cross-package calls) and an "overlay" branch that modifies/adds/deletes
// 120 Go files plus 20 non-Go files (140 changed files total).
func buildGoOverlayRepo(tb testing.TB) (*synthrepo.Repo, string) {
	tb.Helper()
	ctx := context.Background()
	root := tb.TempDir()
	repo, err := synthrepo.Generate(ctx, filepath.Join(root, "repo"), synthrepo.Options{
		Seed:     77,
		Files:    40,
		Packages: 3,
		History:  1,
	})
	if err != nil {
		tb.Fatal(err)
	}
	writeFile := func(rel, content string) {
		tb.Helper()
		full := filepath.Join(repo.Dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			tb.Fatal(err)
		}
	}

	writeFile("internal/gitutil/branch.go", `package gitutil

import "strings"

func DetectDefaultBranch(paths []string) string {
	if len(paths) == 0 {
		return "main"
	}
	return strings.TrimSpace(paths[0])
}

func ResolveIdentity(root string) (string, error) {
	return strings.TrimSpace(root), nil
}
`)
	writeFile("internal/store/store.go", `package store

import "context"

type Store interface {
	Get(ctx context.Context, id string) (string, error)
	ReplaceFile(ctx context.Context, path string) error
	Close() error
}

type BaseStore struct {
	name string
}

func New(name string) *BaseStore { return &BaseStore{name: name} }
func (s *BaseStore) Get(_ context.Context, id string) (string, error) { return s.name + ":" + id, nil }
func (s *BaseStore) ReplaceFile(_ context.Context, _ string) error { return nil }
func (s *BaseStore) Close() error { return nil }
func (s *BaseStore) Name() string { return s.name }
`)
	writeFile("internal/linker/calls.go", `package linker

import (
	"context"
	"example.com/synth/internal/store"
)

type Linker struct {
	s store.Store
}

func New(s store.Store) *Linker { return &Linker{s: s} }

func (l *Linker) linkCalls(ctx context.Context, path string) error {
	_, _ = l.s.Get(ctx, path)
	return l.s.ReplaceFile(ctx, path)
}

func (l *Linker) Run(ctx context.Context, path string) error {
	return l.linkCalls(ctx, path)
}

func NeedsReindex(version int) bool { return version < 2 }
`)

	// Populate 20 packages x 12 Go files = 240 Go files on main.
	const numPkgs = 20
	const filesPerPkg = 12
	for p := 0; p < numPkgs; p++ {
		pkg := fmt.Sprintf("mod%02d", p)
		for f := 0; f < filesPerPkg; f++ {
			var b strings.Builder
			fmt.Fprintf(&b, "package %s\n\nimport (\n\t\"context\"\n\t\"fmt\"\n\t\"example.com/synth/internal/gitutil\"\n\t\"example.com/synth/internal/linker\"\n\t\"example.com/synth/internal/store\"\n)\n\n", pkg)
			typeName := fmt.Sprintf("Worker%02d_%02d", p, f)
			fmt.Fprintf(&b, "type %s struct {\n\tst store.Store\n\tln *linker.Linker\n}\n\n", typeName)
			fmt.Fprintf(&b, "func New%s(st store.Store) *%s {\n\treturn &%s{st: st, ln: linker.New(st)}\n}\n\n", typeName, typeName, typeName)
			fmt.Fprintf(&b, "func (w *%s) Get(ctx context.Context, id string) (string, error) {\n\treturn w.st.Get(ctx, id)\n}\n\n", typeName)
			fmt.Fprintf(&b, "func (w *%s) ReplaceFile(ctx context.Context, path string) error {\n\treturn w.st.ReplaceFile(ctx, path)\n}\n\n", typeName)
			fmt.Fprintf(&b, "func (w *%s) Close() error { return w.st.Close() }\n\n", typeName)
			fmt.Fprintf(&b, "func (w *%s) Run(ctx context.Context, root string) string {\n", typeName)
			if f == 0 {
				fmt.Fprintf(&b, "\tb := gitutil.DetectDefaultBranch([]string{root})\n")
			} else {
				fmt.Fprintf(&b, "\tb := \"main\"\n")
			}
			if f%3 == 0 {
				fmt.Fprintf(&b, "\tid, _ := gitutil.ResolveIdentity(root)\n")
				fmt.Fprintf(&b, "\t_ = w.ln.Run(ctx, id)\n")
			}
			if f%4 == 0 {
				fmt.Fprintf(&b, "\tif linker.NeedsReindex(%d) {\n\t\t_ = w.st.ReplaceFile(ctx, b)\n\t}\n", f)
			}
			fmt.Fprintf(&b, "\tv, _ := w.Get(ctx, b)\n\treturn fmt.Sprintf(\"%%s:%%s\", b, v)\n}\n")
			writeFile(fmt.Sprintf("internal/%s/file_%02d.go", pkg, f), b.String())
		}
	}
	if err := git(repo.Dir, "add", "-A"); err != nil {
		tb.Fatal(err)
	}
	if err := git(repo.Dir, "commit", "-q", "-m", "populate realistic go packages"); err != nil {
		tb.Fatal(err)
	}

	// Create the overlay branch with 120 changed Go files + 20 non-Go files.
	if err := git(repo.Dir, "checkout", "-q", "-b", "overlay"); err != nil {
		tb.Fatal(err)
	}
	// 1) Modify 70 existing Go files across packages (adding new helpers and calls).
	modified := 0
	for p := 0; p < numPkgs && modified < 70; p++ {
		pkg := fmt.Sprintf("mod%02d", p)
		for f := 0; f < 4 && modified < 70; f++ {
			rel := fmt.Sprintf("internal/%s/file_%02d.go", pkg, f)
			full := filepath.Join(repo.Dir, filepath.FromSlash(rel))
			orig, err := os.ReadFile(full)
			if err != nil {
				tb.Fatal(err)
			}
			extra := fmt.Sprintf(`
func (w *Worker%02d_%02d) Name() string { return "worker-%02d-%02d" }

func (w *Worker%02d_%02d) Handle(ctx context.Context, root string) error {
	if linker.NeedsReindex(1) {
		_ = w.ReplaceFile(ctx, root)
	}
	_, _ = gitutil.ResolveIdentity(root)
	return w.Close()
}
`, p, f, p, f, p, f)
			if f == 1 && p < 6 {
				extra += fmt.Sprintf(`
func OverlayBranch_%02d_%02d(root string) string {
	return gitutil.DetectDefaultBranch([]string{root})
}
`, p, f)
			}
			if err := os.WriteFile(full, append(orig, []byte(extra)...), 0o600); err != nil {
				tb.Fatal(err)
			}
			modified++
		}
	}
	// 2) Add 40 brand-new Go files with new structs, interfaces, methods, and calls.
	for i := 0; i < 40; i++ {
		pkg := fmt.Sprintf("mod%02d", i%numPkgs)
		var b strings.Builder
		fmt.Fprintf(&b, "package %s\n\nimport (\n\t\"context\"\n\t\"fmt\"\n\t\"example.com/synth/internal/gitutil\"\n\t\"example.com/synth/internal/linker\"\n\t\"example.com/synth/internal/store\"\n)\n\n", pkg)
		if i%5 == 0 {
			fmt.Fprintf(&b, "type OverlayRunner%02d interface {\n\tRun(ctx context.Context, root string) string\n\tClose() error\n}\n\n", i)
		}
		fmt.Fprintf(&b, "type OverlaySvc%02d struct {\n\tst store.Store\n}\n\n", i)
		fmt.Fprintf(&b, "func NewOverlaySvc%02d(st store.Store) *OverlaySvc%02d { return &OverlaySvc%02d{st: st} }\n\n", i, i, i)
		fmt.Fprintf(&b, "func (o *OverlaySvc%02d) Get(ctx context.Context, id string) (string, error) { return o.st.Get(ctx, id) }\n", i)
		fmt.Fprintf(&b, "func (o *OverlaySvc%02d) ReplaceFile(ctx context.Context, p string) error { return o.st.ReplaceFile(ctx, p) }\n", i)
		fmt.Fprintf(&b, "func (o *OverlaySvc%02d) Close() error { return o.st.Close() }\n", i)
		fmt.Fprintf(&b, "func (o *OverlaySvc%02d) String() string { return fmt.Sprint(\"svc\", %d) }\n", i, i)
		fmt.Fprintf(&b, "func (o *OverlaySvc%02d) Run(ctx context.Context, root string) string {\n", i)
		if i%4 == 0 {
			fmt.Fprintf(&b, "\tb := gitutil.DetectDefaultBranch([]string{root})\n")
		} else {
			fmt.Fprintf(&b, "\tb, _ := gitutil.ResolveIdentity(root)\n")
		}
		fmt.Fprintf(&b, "\tif linker.NeedsReindex(0) {\n\t\t_ = o.st.ReplaceFile(ctx, b)\n\t}\n\tv, _ := o.Get(ctx, b)\n\treturn fmt.Sprintf(\"%%s/%%s\", b, v)\n}\n")
		writeFile(fmt.Sprintf("internal/%s/overlay_%02d.go", pkg, i), b.String())
	}
	// 3) Delete 10 Go files from main.
	for i := 0; i < 10; i++ {
		rel := fmt.Sprintf("internal/mod%02d/file_11.go", i)
		if err := os.Remove(filepath.Join(repo.Dir, filepath.FromSlash(rel))); err != nil {
			tb.Fatal(err)
		}
	}
	// 4) Add 20 non-Go docs so total changed files = 140 (120 Go + 20 non-Go).
	for i := 0; i < 20; i++ {
		writeFile(fmt.Sprintf("docs/overlay_note_%02d.md", i), fmt.Sprintf("# Overlay Note %02d\n\nDocuments overlay change %d.\n", i, i))
	}
	if err := git(repo.Dir, "add", "-A"); err != nil {
		tb.Fatal(err)
	}
	if err := git(repo.Dir, "commit", "-q", "-m", "overlay with 120 changed go files and 20 docs"); err != nil {
		tb.Fatal(err)
	}
	overlayCommitCmd := exec.Command("git", "rev-parse", "HEAD")
	overlayCommitCmd.Dir = repo.Dir
	out, err := overlayCommitCmd.Output()
	if err != nil {
		tb.Fatal(err)
	}
	overlayHead := strings.TrimSpace(string(out))

	// Return main checkout to main so the warm daemon indexes main.
	if err := git(repo.Dir, "checkout", "-q", "main"); err != nil {
		tb.Fatal(err)
	}
	return repo, overlayHead
}

var timingFieldRE = regexp.MustCompile(`([a-z_]+)=(\d+)(ms)?`)

func parseTimingLine(line string) map[string]int64 {
	out := map[string]int64{}
	for _, m := range timingFieldRE.FindAllStringSubmatch(line, -1) {
		v, err := strconv.ParseInt(m[2], 10, 64)
		if err == nil {
			out[m[1]] = v
		}
	}
	return out
}

// BenchmarkWorktreeFirstQuery measures the first `callers` query on a brand-new
// worktree with a 120-Go-file (140-file total) overlay through a warm daemon,
// reporting end-to-end latency and per-phase timings from CODEEAGLE_TIMINGS=1.
func BenchmarkWorktreeFirstQuery(b *testing.B) {
	b.StopTimer()
	if _, err := exec.LookPath("git"); err != nil {
		b.Skipf("git unavailable: %v", err)
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			b.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	b.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	b.Setenv("CODEEAGLE_TIMINGS_JSON", "")

	repo, overlayHead := buildGoOverlayRepo(b)

	exe, err := os.Executable()
	if err != nil {
		b.Fatal(err)
	}

	var (
		sumFirstMS, sumWarmMS                    float64
		sumPrepareMS, sumAcquireMS, sumResolveMS float64
		sumDiffMS, sumParseMS, sumPublishMS      float64
		sumViewIndexMS, sumResolutionMS          float64
		sumHits, sumMisses                       float64
	)

	for i := 0; i < b.N; i++ {
		home := b.TempDir()
		cfgdir := filepath.Join(home, "cfg")
		if err := os.Mkdir(cfgdir, 0o700); err != nil {
			b.Fatal(err)
		}
		db := filepath.Join(home, "db")
		cfg := fmt.Sprintf("repositories:\n  - path: %q\ngraph:\n  db_path: %q\nagents:\n  embedding_provider: %s\n  embedding_model: bow32-v1\ndocs:\n  provider: %s\nrelations:\n  enabled: false\n", repo.Dir, db, offlineProvider, offlineProvider)
		if err := os.WriteFile(filepath.Join(cfgdir, "config.yaml"), []byte(cfg), 0o600); err != nil {
			b.Fatal(err)
		}
		registry := fmt.Sprintf("projects:\n  - name: bench\n    root: %q\n    config_dir: %q\n", repo.Dir, cfgdir)
		if err := os.WriteFile(filepath.Join(home, ".codeeagle.conf"), []byte(registry), 0o600); err != nil {
			b.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestWorkerBenchProcess$")
		cmd.Dir = repo.Dir
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + home,
			"CODEEAGLE_BENCH_WORKER=1",
			"CODEEAGLE_TIMINGS=1",
		}
		logPath := filepath.Join(home, "worker.log")
		logFile, err := os.Create(logPath)
		if err != nil {
			cancel()
			b.Fatal(err)
		}
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		if err := cmd.Start(); err != nil {
			logFile.Close()
			cancel()
			b.Fatal(err)
		}
		stopWorker := func() {
			_ = cmd.Process.Signal(os.Interrupt)
			_ = cmd.Wait()
			_ = logFile.Close()
			cancel()
		}

		for {
			data, _ := os.ReadFile(logPath)
			if strings.Contains(string(data), "project(s)") {
				break
			}
			if ctx.Err() != nil {
				stopWorker()
				b.Fatalf("worker startup timeout: %s", data)
			}
			time.Sleep(20 * time.Millisecond)
		}
		client, err := daemon.Discover(db)
		if err != nil {
			stopWorker()
			b.Fatal(err)
		}
		// Warm up main index so daemon has main materialized and warm.
		if _, err := client.Call(ctx, daemon.Request{Operation: "index", ViewRoot: repo.Dir}); err != nil {
			stopWorker()
			b.Fatal(err)
		}
		payload, _ := json.Marshal(search.SymbolRequest{Method: "callers", Name: "DetectDefaultBranch", Limit: 200})
		if _, err := client.Call(ctx, daemon.Request{Operation: "callers", ViewRoot: repo.Dir, Payload: payload}); err != nil {
			stopWorker()
			b.Fatal(err)
		}

		// Record log offset before creating the fresh worktree and running first query.
		beforeLog, _ := os.ReadFile(logPath)
		logOffset := len(beforeLog)

		wtDir, err := repo.Worktree(ctx, fmt.Sprintf("fresh-%d", i), overlayHead, true)
		if err != nil {
			stopWorker()
			b.Fatal(err)
		}

		b.StartTimer()
		startFirst := time.Now()
		reply, err := client.Call(ctx, daemon.Request{Operation: "callers", ViewRoot: wtDir, Payload: payload})
		firstDur := time.Since(startFirst)
		b.StopTimer()
		if err != nil {
			stopWorker()
			b.Fatal(err)
		}
		var res search.SymbolResult
		if err := json.Unmarshal(reply.Payload, &res); err != nil {
			stopWorker()
			b.Fatal(err)
		}
		// Expected callers: 20 main file_00.go + 6 modified file_01.go + 10 overlay_*.go = 36 callers.
		if len(res.Results) != 36 {
			stopWorker()
			b.Fatalf("expected 36 callers of DetectDefaultBranch on overlay, got %d", len(res.Results))
		}

		startWarm := time.Now()
		if _, err := client.Call(ctx, daemon.Request{Operation: "callers", ViewRoot: wtDir, Payload: payload}); err != nil {
			stopWorker()
			b.Fatal(err)
		}
		warmDur := time.Since(startWarm)

		afterLog, _ := os.ReadFile(logPath)
		stopWorker()
		_ = git(repo.Dir, "worktree", "remove", "--force", wtDir)

		delta := ""
		if len(afterLog) > logOffset {
			delta = string(afterLog[logOffset:])
		}
		var (
			firstSymbolSeen                                            bool
			diffMS, parseMS, publishMS, viewIdxMS, resMS, hits, misses int64
		)
		for _, line := range strings.Split(delta, "\n") {
			line = strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "symbols daemon callers ") && !firstSymbolSeen:
				firstSymbolSeen = true
				f := parseTimingLine(line)
				sumPrepareMS += float64(f["prepare"])
				sumAcquireMS += float64(f["acquire"])
				sumResolveMS += float64(f["resolve"])
			case strings.HasPrefix(line, "layer build "):
				f := parseTimingLine(line)
				diffMS += f["diff"]
				parseMS += f["parse"]
				hits += f["cache_hits"]
				misses += f["cache_misses"]
			case strings.HasPrefix(line, "layer publish "):
				f := parseTimingLine(line)
				publishMS += f["total"]
			case strings.HasPrefix(line, "layer view_index "):
				f := parseTimingLine(line)
				viewIdxMS += f["total"]
			case strings.HasPrefix(line, "layer resolution "):
				f := parseTimingLine(line)
				resMS += f["total"]
			}
		}
		sumFirstMS += float64(firstDur.Microseconds()) / 1000
		sumWarmMS += float64(warmDur.Microseconds()) / 1000
		sumDiffMS += float64(diffMS)
		sumParseMS += float64(parseMS)
		sumPublishMS += float64(publishMS)
		sumViewIndexMS += float64(viewIdxMS)
		sumResolutionMS += float64(resMS)
		sumHits += float64(hits)
		sumMisses += float64(misses)

		if i == 0 {
			b.Logf("first_query=%s warm_query=%s\n--- worker phase log ---\n%s", firstDur, warmDur, strings.TrimSpace(delta))
		}
	}
	n := float64(b.N)
	b.ReportMetric(sumFirstMS/n, "first_query_ms")
	b.ReportMetric(sumWarmMS/n, "warm_query_ms")
	b.ReportMetric(sumPrepareMS/n, "prepare_ms")
	b.ReportMetric(sumAcquireMS/n, "acquire_ms")
	b.ReportMetric(sumResolveMS/n, "resolve_ms")
	b.ReportMetric(sumDiffMS/n, "layer_diff_ms")
	b.ReportMetric(sumParseMS/n, "layer_parse_ms")
	b.ReportMetric(sumPublishMS/n, "layer_publish_ms")
	b.ReportMetric(sumViewIndexMS/n, "view_index_ms")
	b.ReportMetric(sumResolutionMS/n, "resolution_ms")
	b.ReportMetric(sumHits/n, "parse_hits")
	b.ReportMetric(sumMisses/n, "parse_misses")
}

// TestWorktreeOverlayCallersExactness verifies that first-query targeted
// resolution on a 120-Go-file worktree overlay returns identical callers to a
// materialized index built directly on that overlay for DetectDefaultBranch,
// ResolveIdentity, NeedsReindex, linkCalls, and ReplaceFile.
func TestWorktreeOverlayCallersExactness(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("CODEEAGLE_TIMINGS_JSON", "")

	ctx := context.Background()
	repo, overlayHead := buildGoOverlayRepo(t)
	wtDir, err := repo.Worktree(ctx, "verify-overlay", overlayHead, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = git(repo.Dir, "worktree", "remove", "--force", wtDir) }()

	// Build a ground-truth materialized index directly from a standalone clone
	// checked out at the overlay commit (no overlay layers involved).
	refRoot := t.TempDir()
	refRepo := filepath.Join(refRoot, "refrepo")
	if err := git(repo.Dir, "clone", "-q", repo.Dir, refRepo); err != nil {
		t.Fatal(err)
	}
	if err := git(refRepo, "checkout", "-q", "-B", "main", overlayHead); err != nil {
		t.Fatal(err)
	}
	refCfgDir := filepath.Join(refRoot, "refcfg")
	if err := os.MkdirAll(refCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	refCfg := &config.Config{ConfigDir: refCfgDir}
	refCfg.Repositories = []config.RepositoryConfig{{Path: refRepo}}
	refCfg.Watch.Exclude = []string{".git", "**/.git/**"}
	refCfg.Agents.EmbeddingProvider = offlineProvider
	refCfg.Agents.EmbeddingModel = "bow32-v1"
	refCfg.Docs.Provider = offlineProvider
	disabled := false
	refCfg.Relations.Enabled = &disabled
	if err := cli.RunSync(ctx, refCfg, []string{refRepo}, false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	refStore, _, err := embedded.OpenReadWrite(refCfg, []string{refRepo}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer refStore.Close()

	// Build main index and overlay index on the real repo store, then query
	// each symbol through the layered view.
	layerCfgDir := filepath.Join(refRoot, "layercfg")
	if err := os.MkdirAll(layerCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mainCfg := &config.Config{ConfigDir: layerCfgDir}
	mainCfg.Repositories = []config.RepositoryConfig{{Path: repo.Dir}}
	mainCfg.Watch.Exclude = []string{".git", "**/.git/**"}
	mainCfg.Agents.EmbeddingProvider = offlineProvider
	mainCfg.Agents.EmbeddingModel = "bow32-v1"
	mainCfg.Docs.Provider = offlineProvider
	mainCfg.Relations.Enabled = &disabled
	if err := cli.RunSync(ctx, mainCfg, []string{repo.Dir}, false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	wtCfg := *mainCfg
	wtCfg.Repositories = []config.RepositoryConfig{{Path: wtDir}}
	if err := cli.RunSync(ctx, &wtCfg, []string{wtDir}, false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	layerBase, _, err := embedded.OpenReadWrite(&wtCfg, []string{wtDir}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer layerBase.Close()
	layerView, err := layerBase.WithDirtyLayers(ctx, []string{wtDir})
	if err != nil {
		t.Fatal(err)
	}

	symbols := []string{"DetectDefaultBranch", "ResolveIdentity", "NeedsReindex", "linkCalls", "ReplaceFile"}
	callersCtx := embedded.WithIncomingCallsOnly(ctx)
	for _, sym := range symbols {
		want, err := search.Symbols(ctx, refStore, search.SymbolRequest{Method: "callers", Name: sym, Limit: 200})
		if err != nil {
			t.Fatalf("ref callers %s: %v", sym, err)
		}
		start := time.Now()
		got, err := search.Symbols(callersCtx, layerView, search.SymbolRequest{Method: "callers", Name: sym, Limit: 200})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("layer callers %s: %v", sym, err)
		}
		t.Logf("callers %-20s hits=%d truncated=%v elapsed=%s", sym, len(got.Results), got.Truncated, elapsed)
		if got.Truncated != want.Truncated {
			t.Fatalf("%s truncated=%v want %v", sym, got.Truncated, want.Truncated)
		}
		wantJSON, _ := json.Marshal(want.Results)
		gotJSON, _ := json.Marshal(got.Results)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("%s callers mismatch:\nwant (%d): %s\ngot  (%d): %s", sym, len(want.Results), wantJSON, len(got.Results), gotJSON)
		}
	}
}
