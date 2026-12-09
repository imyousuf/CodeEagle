package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
)

func TestGitSyncDefersDocumentsWithoutProvider(t *testing.T) {
	ctx := context.Background()
	r, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1, NonCodeFiles: 2})
	if err != nil {
		t.Fatal(err)
	}
	const provider = "smoke-disabled"
	docs.RegisterProvider(provider, func(docs.Config) (docs.Provider, error) { return nil, nil })
	embedding.RegisterProvider(provider, func(embedding.Config) (embedding.Provider, error) { return nil, nil })
	cfg := &config.Config{ConfigDir: t.TempDir(), Repositories: []config.RepositoryConfig{{Path: r.Dir}}, Languages: []string{"go"}}
	cfg.Docs.Provider = provider
	cfg.Agents.EmbeddingProvider = provider
	var lines []string
	log := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	if err := RunSync(ctx, cfg, []string{r.Dir}, false, false, log, log); err != nil {
		t.Fatal(err)
	}
	output := strings.Join(lines, "\n")
	if strings.Contains(output, "[queue] Processing") || !strings.Contains(output, "jobs pending") {
		t.Fatalf("git code lane drained enrichment:\n%s", output)
	}
}
