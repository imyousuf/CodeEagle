package config

import (
	"github.com/spf13/viper"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadFileIsolated(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".CodeEagle")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("project:\n  name: ${CE_DAEMON_TEST_NAME}\nrepositories:\n  - path: src\ngraph:\n  db_path: data/graph\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CE_DAEMON_TEST_NAME", "")
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("CE_DAEMON_TEST_NAME=isolated\n"), 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Getwd()
	flag := viper.GetString("config_file")
	cfg, err := LoadFile(path, root)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Project.Name != "isolated" || cfg.Repositories[0].Path != filepath.Join(root, "src") || cfg.Graph.DBPath != filepath.Join(root, "data/graph") {
		t.Fatal("explicit config resolution failed")
	}
	if cfg.Vector.BackfillLimit != 2000 {
		t.Fatal("defaults missing")
	}
	after, _ := os.Getwd()
	if after != before || viper.GetString("config_file") != flag || os.Getenv("CE_DAEMON_TEST_NAME") != "" {
		t.Fatal("loader mutated process state")
	}
}
