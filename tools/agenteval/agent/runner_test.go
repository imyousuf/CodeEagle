package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testOptions(t *testing.T) Options {
	t.Helper()
	root, e := filepath.Abs("../../..")
	if e != nil {
		t.Fatal(e)
	}
	return Options{Repo: root, Set: filepath.Join(root, "eval/questions/ce-smoke.jsonl"), Config: filepath.Join(root, "eval/config.yaml"), Prompts: filepath.Join(root, "eval/prompts"), MCP: filepath.Join(root, "eval/mcp-codeeagle.json"), Out: filepath.Join(t.TempDir(), "run"), Claude: "claude", Arms: "A,B-cli,B-mcp", Reps: 2, Dry: true, Timeout: time.Minute}
}
func TestPlanArmsAndIsolation(t *testing.T) {
	o := testOptions(t)
	m, e := Plan(o)
	if e != nil {
		t.Fatal(e)
	}
	if len(m.Jobs) != len(m.Questions)*6 {
		t.Fatal(len(m.Jobs))
	}
	if _, e = os.Stat(o.Out); !os.IsNotExist(e) {
		t.Fatal("dry run wrote files")
	}
	for _, j := range m.Jobs {
		cmd := j.Command.String()
		if !strings.Contains(cmd, "--safe-mode") || strings.Contains(cmd, "--bare") || strings.Contains(cmd, "API_KEY") || strings.Contains(cmd, "Task,") {
			t.Fatal(cmd)
		}
		if !strings.Contains(cmd, Allow) {
			t.Fatal(cmd)
		}
		if strings.Contains(cmd, "Bash(codeeagle:*)") != (j.Arm == "B-cli") {
			t.Fatal(cmd)
		}
		if strings.Contains(cmd, "mcp__codeeagle__*") != (j.Arm == "B-mcp") {
			t.Fatal(cmd)
		}
		if j.Arm == "A" && !strings.Contains(cmd, `{"mcpServers":{}}`) {
			t.Fatal(cmd)
		}
	}
	again, e := Plan(o)
	if e != nil {
		t.Fatal(e)
	}
	a, _ := json.Marshal(m.Jobs)
	b, _ := json.Marshal(again.Jobs)
	if !bytes.Equal(a, b) {
		t.Fatal("order not reproducible")
	}
	o.Arms = "A,A"
	if _, e = Plan(o); e == nil {
		t.Fatal("duplicate arms accepted")
	}
}
func TestInitHomeOnlyLinksSubscription(t *testing.T) {
	auth := t.TempDir()
	if e := os.Mkdir(filepath.Join(auth, ".claude"), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(auth, ".claude", ".credentials.json"), []byte(`{"fixture":true}`), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(auth, ".claude", "settings.json"), []byte(`{"hooks":{}}`), 0600); e != nil {
		t.Fatal(e)
	}
	home := filepath.Join(t.TempDir(), "agent")
	if e := InitHome(home, auth); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(home, ".claude", "settings.json")); !os.IsNotExist(e) {
		t.Fatal("settings leaked")
	}
	link, e := os.Readlink(filepath.Join(home, ".claude", ".credentials.json"))
	if e != nil || link != filepath.Join(auth, ".claude", ".credentials.json") {
		t.Fatal(link, e)
	}
}
func TestReplayUsesSavedStreams(t *testing.T) {
	dir := t.TempDir()
	raw, e := os.ReadFile("testdata/session.jsonl")
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, "1.jsonl"), raw, 0600); e != nil {
		t.Fatal(e)
	}
	meta := Record{QID: "q", Arm: "A", Rep: 1, Cost: .2, Attempts: 2, WallDurationMS: 2000}
	if e = SaveAttempts(filepath.Join(dir, "1.jsonl"), []Attempt{{Stdout: []byte(`{"type":"result","is_error":true,"result":"rate limit","usage":{"input_tokens":7},"total_cost_usd":0.075}`)}}); e != nil {
		t.Fatal(e)
	}
	if e = WriteJSON(filepath.Join(dir, "1.jsonl.meta.json"), meta); e != nil {
		t.Fatal(e)
	}
	if e = WriteJSON(filepath.Join(dir, "agent-manifest.json"), Manifest{Jobs: []Job{{Raw: "1.jsonl"}}}); e != nil {
		t.Fatal(e)
	}
	_, rows, e := Replay(dir)
	if e != nil || len(rows) != 1 {
		t.Fatal(rows, e)
	}
	if rows[0].Cost != .2 || rows[0].ToolCalls["codeeagle"] != 2 || rows[0].QID != "q" || rows[0].InputTokens != 107 {
		t.Fatal(rows)
	}
}

func TestRunWithFixtureProcesses(t *testing.T) {
	o := testOptions(t)
	o.Dry = false
	o.Reps = 1
	o.CECommit = "binary-source-commit"
	o.Repo = t.TempDir()
	o.AuthHome = t.TempDir()
	write := func(path, text string, mode os.FileMode) {
		t.Helper()
		if e := os.WriteFile(path, []byte(text), mode); e != nil {
			t.Fatal(e)
		}
	}
	if e := os.Mkdir(filepath.Join(o.AuthHome, ".claude"), 0700); e != nil {
		t.Fatal(e)
	}
	write(filepath.Join(o.AuthHome, ".claude", ".credentials.json"), `{"fixture":true}`, 0600)
	binDir := t.TempDir()
	// Only fixture processes run: neither git metadata nor Claude is invoked.
	write(filepath.Join(binDir, "git"), "#!/bin/sh\nif [ \"$1\" = rev-parse ]; then echo fixture-head; fi\n", 0700)
	o.Claude = filepath.Join(binDir, "claude")
	write(o.Claude, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo '2.1.336 (Claude Code)'; else exit 99; fi\n", 0700)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	binary := filepath.Join(binDir, "codeeagle")
	binaryBody := "#!/bin/sh\necho '{}'\n"
	write(binary, binaryBody, 0700)
	index := t.TempDir()
	config := filepath.Join(index, "config.yaml")
	write(config, "project: fixture\n", 0600)
	o.Prepared = filepath.Join(t.TempDir(), "manifest.json")
	if e := WriteJSON(o.Prepared, Prepared{Repo: o.Repo, HEAD: "fixture-head", BinarySHA: Hash([]byte(binaryBody)), Home: index, Config: config, Generation: json.RawMessage("7")}); e != nil {
		t.Fatal(e)
	}
	m, e := Plan(o)
	if e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile("testdata/session.jsonl")
	if e != nil {
		t.Fatal(e)
	}
	pool, _ := NewPool(3, 1, 30)
	pool.Execute = func(ctx context.Context, c Command) (Output, error) {
		for _, v := range c.Env {
			if strings.Contains(v, "API_KEY") {
				t.Error("API key leaked")
			}
		}
		for i, a := range c.Args {
			if a == "--append-system-prompt-file" {
				if _, e := os.Stat(c.Args[i+1]); e != nil {
					t.Error(e)
				}
			}
		}
		return Output{Stdout: raw}, nil
	}
	rows, e := Run(context.Background(), m, binary, pool)
	if e != nil {
		t.Fatal(e)
	}
	if len(rows) != 12 || rows[0].CECommit != o.CECommit || string(rows[0].IndexGeneration) != "7" {
		t.Fatalf("rows: %+v", rows)
	}
	saved, replayed, e := Replay(o.Out)
	if e != nil {
		t.Fatal(e)
	}
	if len(replayed) != len(rows) || saved.BinarySHA != Hash([]byte(binaryBody)) {
		t.Fatal("run identity lost")
	}
	wrapper, e := os.ReadFile(filepath.Join(o.Out, "bin", "codeeagle"))
	if e != nil || !strings.Contains(string(wrapper), "export HOME="+Quote(index)) {
		t.Fatal(string(wrapper), e)
	}
	if _, e = Run(context.Background(), m, binary, pool); e == nil {
		t.Fatal("overwrote run")
	}
}
