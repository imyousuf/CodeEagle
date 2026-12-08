package timings_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/cli"
	"github.com/imyousuf/CodeEagle/internal/cli/timings"
	"github.com/imyousuf/CodeEagle/internal/config"
)

// Exercise RunSync rather than just the renderer, including the worker's
// environment-only path and reports on failures before indexing starts.
func TestRunSyncTimingOutputs(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", root)
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "example.go"), []byte("package example\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name              string
		table, json, fail bool
	}{
		{name: "default"},
		{name: "table", table: true},
		{name: "worker", json: true},
		{name: "both", table: true, json: true},
		{name: "early failure", table: true, json: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CODEEAGLE_TIMINGS_JSON", "")
			if tc.json {
				t.Setenv("CODEEAGLE_TIMINGS_JSON", "1")
			}
			cfg := &config.Config{ConfigDir: filepath.Join(root, strings.ReplaceAll(tc.name, " ", "-"))}
			// Unknown explicit providers disable detection without contacting
			// local services, credentials or a model.
			cfg.Docs.Provider = "timings-test-disabled"
			cfg.Agents.EmbeddingProvider = "timings-test-disabled"
			if tc.fail {
				cfg.ConfigDir = "" // no DB path: fail before any phase
			}
			stderr, err := os.CreateTemp(root, "stderr-*")
			if err != nil {
				t.Fatal(err)
			}
			defer stderr.Close()
			previous := os.Stderr
			os.Stderr = stderr
			defer func() { os.Stderr = previous }()
			var out, warnings bytes.Buffer
			log := func(format string, args ...any) { fmt.Fprintf(&out, format+"\n", args...) }
			warn := func(format string, args ...any) { fmt.Fprintf(&warnings, format+"\n", args...) }
			var opts []cli.SyncOption
			if tc.table {
				opts = append(opts, cli.WithTimings())
			}
			err = cli.RunSync(context.Background(), cfg, []string{repo}, false, false, log, warn, opts...)
			if (err != nil) != tc.fail {
				t.Fatalf("RunSync error: %v (want failure: %v)", err, tc.fail)
			}
			if got := strings.Contains(out.String(), "Phase"); got != tc.table {
				t.Fatalf("table present = %v, want %v: %s", got, tc.table, out.String())
			}
			data, err := os.ReadFile(stderr.Name())
			if err != nil {
				t.Fatal(err)
			}
			if !tc.json {
				if len(data) != 0 {
					t.Fatalf("unexpected stderr: %s", data)
				}
				return
			}
			var report timings.Report
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatalf("invalid JSON line: %v: %s", err, data)
			}
			if strings.Count(string(data), "\n") != 1 || report.Success == tc.fail || len(report.PhasesNS) != 8 {
				t.Fatalf("unexpected report: %s", data)
			}
			for phase, ns := range report.PhasesNS {
				if tc.fail && ns != 0 || !tc.fail && ns <= 0 {
					t.Errorf("unexpected %s duration: %d", phase, ns)
				}
			}
		})
	}
}
