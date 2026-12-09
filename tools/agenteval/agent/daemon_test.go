package agent

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestFakeCodeEagleWorker is a subprocess helper invoked by daemon tests via
// os.Args[0] when GO_WANT_FAKE_WORKER=1 is set.
func TestFakeCodeEagleWorker(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_WORKER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) >= 3 && args[0] == "worker" && args[1] == "--project" && args[2] == "project" {
		if marker := os.Getenv("FAKE_WORKER_STARTED"); marker != "" {
			_ = os.WriteFile(marker, []byte(os.Getenv("HOME")), 0600)
		}
		if os.Getenv("FAKE_WORKER_FAIL") == "1" {
			_, _ = os.Stderr.WriteString("simulated worker startup failure\n")
			os.Exit(2)
		}
		sock := filepath.Join(os.Getenv("HOME"), "project", ".CodeEagle", "codeeagle.sock")
		if err := os.MkdirAll(filepath.Dir(sock), 0700); err != nil {
			_, _ = os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(3)
		}
		_ = os.Remove(sock)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			_, _ = os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(4)
		}
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-sigCh
			_ = ln.Close()
		}()
		for {
			conn, err := ln.Accept()
			if err != nil {
				break
			}
			go func(c net.Conn) {
				defer c.Close()
				var req struct {
					Version   int    `json:"version"`
					Operation string `json:"operation"`
				}
				if err := json.NewDecoder(c).Decode(&req); err == nil && req.Version == 1 && req.Operation == "ping" {
					_ = json.NewEncoder(c).Encode(map[string]any{"version": 1})
				}
			}(conn)
		}
		_ = os.Remove(sock)
		if marker := os.Getenv("FAKE_WORKER_STOPPED"); marker != "" {
			_ = os.WriteFile(marker, []byte("stopped"), 0600)
		}
		os.Exit(0)
	}
	// Non-worker invocations (e.g. --config ... find_symbol DetectDefaultBranch).
	_, _ = os.Stdout.WriteString("{}\n")
	os.Exit(0)
}

func makeShortIndexHome(t *testing.T) (index, config string) {
	t.Helper()
	index, err := os.MkdirTemp("/tmp", "ce-d-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(index) })
	cfgDir := filepath.Join(index, "project", ".CodeEagle")
	if err := os.MkdirAll(cfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	config = filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(config, []byte("project: fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return index, config
}

func makeFakeWorkerBinary(t *testing.T, dir string, extraEnv map[string]string) (path, body string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("export GO_WANT_FAKE_WORKER=1\n")
	for k, v := range extraEnv {
		b.WriteString("export " + k + "=" + Quote(v) + "\n")
	}
	b.WriteString("exec " + Quote(os.Args[0]) + " -test.run='^TestFakeCodeEagleWorker$' -- \"$@\"\n")
	body = b.String()
	path = filepath.Join(dir, "codeeagle")
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	return path, body
}

func setupDaemonRunFixtures(t *testing.T, arms string, extraWorkerEnv map[string]string) (Options, string, string, string, *Pool) {
	t.Helper()
	o := testOptions(t)
	o.Dry = false
	o.Reps = 1
	o.Arms = arms
	o.CECommit = "binary-source-commit"
	o.Repo = t.TempDir()
	o.AuthHome = t.TempDir()
	if err := os.Mkdir(filepath.Join(o.AuthHome, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(o.AuthHome, ".claude", ".credentials.json"), []byte(`{"fixture":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte("#!/bin/sh\nif [ \"$1\" = rev-parse ]; then echo fixture-head; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	o.Claude = filepath.Join(binDir, "claude")
	if err := os.WriteFile(o.Claude, []byte("#!/bin/sh\nif [ \"$1\" = --version ]; then echo '2.1.336 (Claude Code)'; else exit 99; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	binary, binaryBody := makeFakeWorkerBinary(t, binDir, extraWorkerEnv)
	index, config := makeShortIndexHome(t)
	o.Prepared = filepath.Join(t.TempDir(), "manifest.json")
	if err := WriteJSON(o.Prepared, Prepared{
		Repo:       o.Repo,
		HEAD:       "fixture-head",
		BinarySHA:  Hash([]byte(binaryBody)),
		Home:       index,
		Config:     config,
		Generation: json.RawMessage("7"),
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("testdata/session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := NewPool(3, 1, 30)
	pool.Execute = func(ctx context.Context, c Command) (Output, error) {
		return Output{Stdout: raw}, nil
	}
	return o, binary, index, config, pool
}

func TestRunStartsVerifiesAndStopsWarmDaemon(t *testing.T) {
	markers := t.TempDir()
	startedFile := filepath.Join(markers, "started")
	stoppedFile := filepath.Join(markers, "stopped")
	o, binary, index, config, pool := setupDaemonRunFixtures(t, "A,B-cli,B-mcp", map[string]string{
		"FAKE_WORKER_STARTED": startedFile,
		"FAKE_WORKER_STOPPED": stoppedFile,
	})
	m, err := Plan(o)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := Run(context.Background(), m, binary, pool)
	if err != nil {
		t.Fatal(err)
	}
	gotHome, err := os.ReadFile(startedFile)
	if err != nil || string(gotHome) != index {
		t.Fatalf("expected worker started under HOME=%q, got %q (err=%v)", index, string(gotHome), err)
	}
	if _, err := os.ReadFile(stoppedFile); err != nil {
		t.Fatalf("expected worker stopped when Run returned: %v", err)
	}
	sock := DaemonSocketPath(Prepared{Home: index, Config: config})
	if err := PingDaemon(context.Background(), sock); err == nil {
		t.Fatalf("daemon socket %s still responding after Run returned", sock)
	}
	bCount, aCount := 0, 0
	for _, r := range rows {
		if r.Arm == "A" {
			aCount++
			if r.DaemonServed {
				t.Errorf("arm A record should have DaemonServed=false: %+v", r)
			}
		} else {
			bCount++
			if !r.DaemonServed {
				t.Errorf("arm %s record should have DaemonServed=true: %+v", r.Arm, r)
			}
		}
	}
	if aCount == 0 || bCount == 0 {
		t.Fatalf("unexpected arm counts a=%d b=%d", aCount, bCount)
	}
	saved, replayed, err := Replay(o.Out)
	if err != nil {
		t.Fatal(err)
	}
	if saved.DaemonMode != "started" || saved.DaemonSocket != sock {
		t.Fatalf("manifest daemon metadata = (%q, %q), want (started, %q)", saved.DaemonMode, saved.DaemonSocket, sock)
	}
	for _, r := range replayed {
		want := r.Arm != "A"
		if r.DaemonServed != want {
			t.Errorf("replayed %s/%s DaemonServed=%v, want %v", r.QID, r.Arm, r.DaemonServed, want)
		}
	}
}

func TestRunReusesExistingDaemonAndLeavesItRunning(t *testing.T) {
	markers := t.TempDir()
	startedFile := filepath.Join(markers, "started")
	o, binary, index, config, pool := setupDaemonRunFixtures(t, "A,B-cli", map[string]string{
		"FAKE_WORKER_STARTED": startedFile,
	})
	sock := DaemonSocketPath(Prepared{Home: index, Config: config})
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var req struct {
					Version   int    `json:"version"`
					Operation string `json:"operation"`
				}
				if err := json.NewDecoder(conn).Decode(&req); err == nil && req.Version == 1 && req.Operation == "ping" {
					_ = json.NewEncoder(conn).Encode(map[string]any{"version": 1})
				}
			}(c)
		}
	}()

	m, err := Plan(o)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := Run(context.Background(), m, binary, pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(startedFile); !os.IsNotExist(err) {
		t.Fatalf("should have reused existing daemon instead of starting a new worker")
	}
	if err := PingDaemon(context.Background(), sock); err != nil {
		t.Fatalf("reused daemon should still be running after Run: %v", err)
	}
	for _, r := range rows {
		want := r.Arm != "A"
		if r.DaemonServed != want {
			t.Errorf("%s/%s DaemonServed=%v, want %v", r.QID, r.Arm, r.DaemonServed, want)
		}
	}
	saved, err := ReadManifest(o.Out)
	if err != nil {
		t.Fatal(err)
	}
	if saved.DaemonMode != "reused" {
		t.Fatalf("manifest DaemonMode = %q, want reused", saved.DaemonMode)
	}
}

func TestRunColdResetSkipsWarmDaemonAndRecordsNotServed(t *testing.T) {
	markers := t.TempDir()
	startedFile := filepath.Join(markers, "started")
	resetLog := filepath.Join(markers, "resets")
	o, binary, index, _, pool := setupDaemonRunFixtures(t, "A,B-cli", map[string]string{
		"FAKE_WORKER_STARTED": startedFile,
	})
	hook := filepath.Join(markers, "cold-reset.sh")
	hookScript := "#!/bin/sh\necho \"$CE_EVAL_HOME\" >> " + Quote(resetLog) + "\n"
	if err := os.WriteFile(hook, []byte(hookScript), 0700); err != nil {
		t.Fatal(err)
	}
	o.ColdReset = hook
	m, err := Plan(o)
	if err != nil {
		t.Fatal(err)
	}
	if m.CacheMode != "cold-daemon" || m.Config.Concurrency != 1 {
		t.Fatalf("cold plan = mode:%q concurrency:%d", m.CacheMode, m.Config.Concurrency)
	}
	rows, err := Run(context.Background(), m, binary, pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(startedFile); !os.IsNotExist(err) {
		t.Fatalf("cold-reset mode must not start a warm daemon")
	}
	resets, err := os.ReadFile(resetLog)
	if err != nil || !strings.Contains(string(resets), index) {
		t.Fatalf("cold-reset hook did not record CE_EVAL_HOME=%q: %q (err=%v)", index, string(resets), err)
	}
	for _, r := range rows {
		if r.DaemonServed {
			t.Errorf("cold run %s/%s should have DaemonServed=false", r.QID, r.Arm)
		}
		if r.CacheMode != "cold-daemon" {
			t.Errorf("cold run %s/%s CacheMode=%q, want cold-daemon", r.QID, r.Arm, r.CacheMode)
		}
	}
	saved, err := ReadManifest(o.Out)
	if err != nil {
		t.Fatal(err)
	}
	if saved.DaemonMode != "cold" {
		t.Fatalf("manifest DaemonMode = %q, want cold", saved.DaemonMode)
	}
}

func TestStartOrReuseDaemonFailsFastOnEarlyExit(t *testing.T) {
	binDir := t.TempDir()
	binary, _ := makeFakeWorkerBinary(t, binDir, map[string]string{"FAKE_WORKER_FAIL": "1"})
	index, config := makeShortIndexHome(t)
	start := time.Now()
	_, err := StartOrReuseDaemon(context.Background(), binary, Prepared{Home: index, Config: config}, filepath.Join(t.TempDir(), "daemon.log"), 15*time.Second)
	if err == nil {
		t.Fatal("expected error when worker exits immediately")
	}
	if !strings.Contains(err.Error(), "simulated worker startup failure") {
		t.Fatalf("expected worker stderr in error, got: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %v to detect early worker exit; should fail fast", time.Since(start))
	}
}
