package e2e_test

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

	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
)

// This runs the public worker, including discovery, fsnotify and its daemon
// queues. Reads are warmed before saving so lazy acquisition cannot hide a
// missing watcher. The configured root excludes both linked worktrees.
func TestSaveVisibility(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1, Branches: 2, Worktrees: 3, Detached: 1, DiffSizes: []int{0}, NonCodeFiles: 2})
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	dir := filepath.Join(home, "cfg")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(home, "db")
	config := fmt.Sprintf("repositories:\n  - path: %q\nlanguages: [go]\ngraph:\n  db_path: %q\n", r.Dir, db)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	registry := fmt.Sprintf("projects:\n  - name: smoke\n    root: %q\n    config_dir: %q\n", r.Dir, dir)
	if err := os.WriteFile(filepath.Join(home, ".codeeagle.conf"), []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal([]string{"worker"})
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCLIProcess$")
	cmd.Dir = r.Dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CODEEAGLE_VIEW_TEST_HELPER=1", "CODEEAGLE_VIEW_TEST_ARGS=" + string(args)}
	logPath := filepath.Join(home, "worker.log")
	log, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout = log
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		err := cmd.Wait()
		if err != nil {
			data, _ := os.ReadFile(logPath)
			t.Errorf("worker: %v\n%s", err, data)
		}
	}()
	for {
		data, _ := os.ReadFile(logPath)
		if strings.Contains(string(data), "project(s)") {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("watch startup: %s", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	client, err := daemon.Discover(db)
	if err != nil {
		t.Fatal(err)
	}
	late, err := r.Worktree(ctx, "late", r.MainCommit, true)
	if err != nil {
		t.Fatal(err)
	}
	for {
		data, _ := os.ReadFile(logPath)
		if strings.Contains(string(data), "Watching root "+late+" for") {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("new worktree never watched: %s", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, root := range r.Worktrees {
		if _, err := client.Call(ctx, daemon.Request{Operation: "index", ViewRoot: root}); err != nil {
			t.Fatal(err)
		}
	}
	for i, root := range r.Worktrees {
		name := fmt.Sprintf("SavedSymbol%d", i)
		start := time.Now()
		if err := os.WriteFile(filepath.Join(root, "packages/p000/entry.go"), []byte("package p000\nfunc "+name+"() {}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(search.SymbolRequest{Method: "find_symbol", Name: name})
		for {
			response, err := client.Call(ctx, daemon.Request{Operation: "find_symbol", ViewRoot: root, Payload: payload})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(response.Payload), name) {
				break
			}
			if time.Since(start) > 2*time.Second {
				t.Fatalf("save not visible within CI allowance: root=%s response=%s", root, response.Payload)
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Logf("save -> daemon find_symbol: view=%d elapsed=%s (target <1s; CI allowance 2s)", i, time.Since(start))
	}
}
