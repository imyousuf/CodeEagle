package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/tools/agenteval/retrieval"
)

func TestBinaryBuildKeepsCallerHomeAndCaches(t *testing.T) {
	caller := filepath.Join(t.TempDir(), "caller")
	t.Setenv("HOME", caller)
	for _, key := range []string{"GOPATH", "GOCACHE", "GOMODCACHE"} {
		t.Setenv(key, "")
	}
	o := retrieval.Options{Home: filepath.Join(t.TempDir(), "isolated-index"), Repo: ".", Timeout: 10 * time.Second}
	build := buildOptions(o, ".")
	output, _, err := retrieval.Command(build, "env", "GOPATH", "GOCACHE", "GOMODCACHE")
	if err != nil {
		t.Fatalf("go env: %v: %s", err, output)
	}
	expected := []string{filepath.Join(caller, "go"), filepath.Join(caller, ".cache", "go-build"), filepath.Join(caller, "go", "pkg", "mod")}
	if strings.TrimSpace(output) != strings.Join(expected, "\n") {
		t.Fatalf("compiler did not inherit caller cache defaults: %s", output)
	}
	t.Setenv("GOCACHE", filepath.Join(caller, "custom-build-cache"))
	t.Setenv("GOMODCACHE", filepath.Join(caller, "custom-module-cache"))
	output, _, err = retrieval.Command(build, "env", "GOCACHE", "GOMODCACHE")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(output) != os.Getenv("GOCACHE")+"\n"+os.Getenv("GOMODCACHE") {
		t.Fatalf("explicit caches were changed: %s", output)
	}
}

func TestProvisionAbsentInputsAndPreserveExisting(t *testing.T) {
	dir := t.TempDir()
	sha := strings.Repeat("a", 40)
	calls := 0
	o := retrieval.Options{Repo: filepath.Join(dir, "pin"), Binary: filepath.Join(dir, "bin", "codeeagle"), Out: filepath.Join(dir, "run")}
	o.Execute = func(bin string, args []string) (string, float64, error) {
		calls++
		switch {
		case bin == "git" && args[0] == "rev-parse":
			return sha + "\n", 0, nil
		case bin == "git" && args[0] == "worktree":
			if len(args) != 5 || args[1] != "add" || args[2] != "--detach" || args[3] != o.Repo || args[4] != sha {
				t.Fatalf("not a pinned detached checkout: %v", args)
			}
			return "", 0, os.MkdirAll(filepath.Join(o.Repo, "cmd", "codeeagle"), 0755)
		case bin == "go":
			if len(args) != 4 || args[0] != "build" || args[1] != "-o" || args[3] != "./cmd/codeeagle" {
				t.Fatalf("build args %v", args)
			}
			return "", 0, os.WriteFile(args[2], []byte("built"), 0755)
		default:
			t.Fatalf("unexpected command %s %v", bin, args)
			return "", 0, nil
		}
	}
	if e := provision(o, dir, "", sha[:7]); e != nil {
		t.Fatal(e)
	}
	if calls != 4 {
		t.Fatalf("calls %d", calls)
	}
	b, e := os.ReadFile(o.Binary)
	if e != nil || string(b) != "built" {
		t.Fatalf("binary %q: %v", b, e)
	}
	if e = provision(o, dir, "", sha[:7]); e != nil {
		t.Fatal(e)
	}
	if calls != 4 {
		t.Fatal("existing inputs were changed")
	}
}

func TestProvisionRefusesToRecreateManifestInputs(t *testing.T) {
	dir := t.TempDir()
	if e := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{}`), 0644); e != nil {
		t.Fatal(e)
	}
	o := retrieval.Options{Repo: filepath.Join(dir, "missing-copy"), Binary: filepath.Join(dir, "missing-binary"), Out: dir}
	if e := provision(o, dir, "", "1e11f2f"); e == nil || !strings.Contains(e.Error(), "manifest exists") {
		t.Fatalf("expected manifest refusal, got %v", e)
	}
}
