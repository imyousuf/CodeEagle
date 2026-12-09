package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/cli"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/search"
)

func BenchmarkCloneWithoutLocalDefault(b *testing.B) {
	b.StopTimer()
	for i := 0; i < b.N; i++ {
		opts := fixtureOptions(0)
		opts.DefaultBranch = "develop"
		opts.Branches = 2
		f := newFixture(b, opts)
		root, err := f.repo.CloneBranch(context.Background(), "clone", f.repo.Branches[1])
		if err != nil {
			b.Fatal(err)
		}
		f.repo.Dir = root
		f.cfg.Repositories[0].Path = root
		b.StartTimer()
		err = f.sync(false)
		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
	}
}

func TestWorkerBenchProcess(t *testing.T) {
	if os.Getenv("CODEEAGLE_BENCH_WORKER") != "1" {
		return
	}
	os.Args = []string{"codeeagle", "worker"}
	if err := cli.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Measure the actual worker/watch/socket path. Core concurrency benchmarks
// alone cannot catch a project settle timer or an unwatched linked checkout.
func BenchmarkWorkerSaveVisibility(b *testing.B) {
	b.StopTimer()
	opts := fixtureOptions(0)
	opts.Worktrees = 3
	opts.Branches = 2
	opts.Detached = 1
	opts.DiffSizes = []int{0}
	f := newFixture(b, opts)
	home := b.TempDir()
	cfgdir := filepath.Join(home, "cfg")
	if err := os.Mkdir(cfgdir, 0700); err != nil {
		b.Fatal(err)
	}
	db := filepath.Join(home, "db")
	cfg := fmt.Sprintf("repositories:\n  - path: %q\ngraph:\n  db_path: %q\nagents:\n  embedding_provider: %s\n  embedding_model: bow32-v1\ndocs:\n  provider: %s\n", f.repo.Dir, db, offlineProvider, offlineProvider)
	if err := os.WriteFile(filepath.Join(cfgdir, "config.yaml"), []byte(cfg), 0600); err != nil {
		b.Fatal(err)
	}
	registry := fmt.Sprintf("projects:\n  - name: bench\n    root: %q\n    config_dir: %q\n", f.repo.Dir, cfgdir)
	if err := os.WriteFile(filepath.Join(home, ".codeeagle.conf"), []byte(registry), 0600); err != nil {
		b.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestWorkerBenchProcess$")
	cmd.Dir = f.repo.Dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CODEEAGLE_BENCH_WORKER=1"}
	logPath := filepath.Join(home, "worker.log")
	log, err := os.Create(logPath)
	if err != nil {
		b.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout = log
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		if err := cmd.Wait(); err != nil {
			data, _ := os.ReadFile(logPath)
			b.Errorf("worker: %v\n%s", err, data)
		}
	}()
	for {
		data, _ := os.ReadFile(logPath)
		if strings.Contains(string(data), "project(s)") {
			break
		}
		if ctx.Err() != nil {
			b.Fatalf("watch startup: %s", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	client, err := daemon.Discover(db)
	if err != nil {
		b.Fatal(err)
	}
	for _, root := range f.repo.Worktrees {
		if _, err := client.Call(ctx, daemon.Request{Operation: "index", ViewRoot: root}); err != nil {
			b.Fatal(err)
		}
	}
	for v, root := range f.repo.Worktrees {
		b.Run(fmt.Sprintf("View%d", v), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				name := fmt.Sprintf("BenchSaved%d_%d", v, i)
				start := time.Now()
				if err := os.WriteFile(filepath.Join(root, "packages/p000/entry.go"), []byte("package p000\nfunc "+name+"() {}\n"), 0600); err != nil {
					b.Fatal(err)
				}
				payload, _ := json.Marshal(search.SymbolRequest{Method: "find_symbol", Name: name})
				for {
					r, err := client.Call(ctx, daemon.Request{Operation: "find_symbol", ViewRoot: root, Payload: payload})
					if err != nil {
						b.Fatal(err)
					}
					if strings.Contains(string(r.Payload), name) {
						break
					}
					if time.Since(start) > 3*time.Second {
						b.Fatal("save not indexed within 3s")
					}
					time.Sleep(10 * time.Millisecond)
				}
				b.ReportMetric(float64(time.Since(start).Microseconds())/1000, "save_visible_ms")
			}
		})
	}
}
