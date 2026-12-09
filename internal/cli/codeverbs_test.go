package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/cli/codeverbs"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
)

func TestCodeVerbRegistryOwnerAndDirect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo, e := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1})
	if e != nil {
		t.Fatal(e)
	}
	for path, text := range map[string]string{"registry.go": "package registry\nfunc RegistryTarget() int { return 7 }\nfunc RegistryCaller() int { return RegistryTarget() }\n", "registry_test.go": "package registry\nfunc TestRegistryTarget() { RegistryTarget() }\n"} {
		if e := os.WriteFile(filepath.Join(repo.Dir, path), []byte(text), 0600); e != nil {
			t.Fatal(e)
		}
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), Graph: config.GraphConfig{DBPath: t.TempDir()}, Repositories: []config.RepositoryConfig{{Path: repo.Dir}}, Languages: []string{"go"}}
	owner, e := openDaemonOwner(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer owner.Close()
	if e = owner.serve(ctx); e != nil {
		t.Fatal(e)
	}
	for _, mode := range []string{"owner", "direct"} {
		if mode == "direct" {
			owner.Close()
		}
		for _, tc := range []struct{ name, target string }{{"def", "RegistryTarget"}, {"outline", "registry.go"}, {"explain", "RegistryTarget"}, {"pkg", "registry"}, {"tests", "RegistryTarget"}} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				payload, _ := json.Marshal(codeverbs.Request{Target: tc.target, Body: true, Fresh: mode == "owner" && tc.name == "def"})
				raw, e := dispatchCodeVerb(ctx, cfg, tc.name, payload)
				if e != nil {
					t.Fatal(e)
				}
				var result codeverbs.Result
				if e = json.Unmarshal(raw, &result); e != nil {
					t.Fatal(e)
				}
				if result.Generation == 0 || result.View == "" || len(result.Entries) != 1 {
					t.Fatalf("snapshot envelope: %+v", result)
				}
				if tc.name == "def" && len(result.Entries[0].Definitions[0].Body) != 1 {
					t.Fatalf("body: %+v", result.Entries)
				}
				if tc.name == "pkg" && len(result.Entries[0].Packages[0].Card.Signatures) != 2 {
					t.Fatal(string(raw))
				}
			})
		}
	}
	for _, v := range codeverbs.All() {
		c, _, e := rootCmd.Find([]string{v.Name})
		if e != nil || c.Name() != v.Name {
			t.Fatalf("CLI registry missing %s", v.Name)
		}
	}
	tools := codeverbs.Tools(func(ctx context.Context, op string, payload json.RawMessage) (json.RawMessage, error) {
		return dispatchCodeVerb(ctx, cfg, op, payload)
	})
	for _, tool := range tools {
		if tool.Name() == "def" {
			text, ok := tool.Execute(ctx, map[string]any{"target": "RegistryTarget", "body": true})
			if !ok || !strings.Contains(text, "return 7") {
				t.Fatal(text)
			}
		}
	}
}
