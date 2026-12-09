package main

import (
	"path/filepath"
	"testing"
)

func TestAgentDryRunDispatch(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"agent", "--dry-run", "--arms", "A,B-cli,B-mcp", "--reps", "1", "--set", filepath.Join(root, "eval/questions/ce-smoke.jsonl"), "--eval-config", filepath.Join(root, "eval/config.yaml"), "--prompts", filepath.Join(root, "eval/prompts"), "--mcp-template", filepath.Join(root, "eval/mcp-codeeagle.json")}); err != nil {
		t.Fatal(err)
	}
}

func TestManifestIdentityRefusesDrift(t *testing.T) {
	original := Manifest{HEAD: "1e11f2f", BinarySHA256: "abc", Repo: "/copy", Home: "/index", Config: "/index/config.yaml"}
	if e := sameIdentity(original, original); e != nil {
		t.Fatal(e)
	}
	mutations := []func(*Manifest){func(m *Manifest) { m.HEAD = "other" }, func(m *Manifest) { m.BinarySHA256 = "other" }, func(m *Manifest) { m.Repo = "other" }, func(m *Manifest) { m.Home = "other" }, func(m *Manifest) { m.Config = "other" }}
	for _, mutate := range mutations {
		m := original
		mutate(&m)
		if sameIdentity(original, m) == nil {
			t.Fatalf("accepted drift %+v", m)
		}
	}
}
