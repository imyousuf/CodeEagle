package cli

import (
	"bytes"
	"context"
	"github.com/spf13/cobra"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/queue"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/llm"
)

type recordingModel struct{ chats, docs, factories atomic.Int32 }

func (m *recordingModel) Chat(context.Context, string, []llm.Message) (*llm.Response, error) {
	m.chats.Add(1)
	return &llm.Response{Content: "[]"}, nil
}
func (*recordingModel) Model() string     { return "recording" }
func (*recordingModel) Provider() string  { return "recording-model" }
func (*recordingModel) Close() error      { return nil }
func (*recordingModel) Name() string      { return "recording-model" }
func (*recordingModel) ModelName() string { return "recording" }
func (m *recordingModel) ExtractTopics(context.Context, string) (*docs.ExtractionResult, error) {
	m.docs.Add(1)
	return &docs.ExtractionResult{Summary: "recorded summary", Topics: []string{"example"}}, nil
}
func (m *recordingModel) DescribeImage(context.Context, []byte, string) (*docs.ExtractionResult, error) {
	m.docs.Add(1)
	return &docs.ExtractionResult{Summary: "recorded image"}, nil
}

func modelsEnv(t *testing.T) (*config.Config, *recordingModel) {
	t.Helper()
	root := kitGoldenEnv(t)
	m := &recordingModel{}
	llm.RegisterProvider("recording-model", func(llm.Config) (llm.Client, error) { m.factories.Add(1); return m, nil })
	docs.RegisterProvider("recording-model", func(docs.Config) (docs.Provider, error) { return m, nil })
	dir := kitGoldenProject(t, root, "models", filepath.Join("testdata", "kit_golden", "fixture"), "http://unused.invalid", nil)
	path := filepath.Join(dir, "config.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(raw), "auto_summarize: false", "auto_summarize: true\n  llm_provider: recording-model\n  model: recording")
	text = strings.ReplaceAll(text, "auto_link: false", "auto_link: true")
	text = strings.ReplaceAll(text, "docs:\n", "docs:\n  provider: recording-model\n")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "models", "notes.txt"), []byte(strings.Repeat("a document about code and tools ", 10)), 0o644); err != nil {
		t.Fatal(err)
	}
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "models", "picture.png"), picture.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	kitGoldenUseConfig(t, dir)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg, m
}

func assertModelsQueued(t *testing.T, cfg *config.Config, m *recordingModel) {
	t.Helper()
	if m.chats.Load() != 0 || m.docs.Load() != 0 || m.factories.Load() != 0 {
		t.Fatalf("code path invoked model: chats=%d docs=%d clients=%d", m.chats.Load(), m.docs.Load(), m.factories.Load())
	}
	qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer qs.Close()
	stats, err := qs.Stats()
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []queue.JobType{"service-summary", "llm-link", queue.JobDocExtract, queue.JobImageDescribe} {
		if stats.ByType[kind].Pending == 0 {
			t.Errorf("no pending %s: %+v", kind, stats)
		}
	}
}

func TestSyncQueuesModelsWithoutCallingThem(t *testing.T) {
	cfg, m := modelsEnv(t)
	if err := RunSync(context.Background(), cfg, repoPaths(cfg), false, false, func(string, ...any) {}, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	assertModelsQueued(t, cfg, m)
}

type cancelIndexWriter struct{ cancel context.CancelFunc }

func (w cancelIndexWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("Initial indexing complete:")) {
		w.cancel()
	}
	return len(p), nil
}

func TestWatchQueuesModelsWithoutCallingThem(t *testing.T) {
	cfg, m := modelsEnv(t)
	previous := verbose
	verbose = true
	t.Cleanup(func() { verbose = previous })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := newWatchCmd()
	cmd.SetContext(ctx)
	cmd.SetOut(cancelIndexWriter{cancel})
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	assertModelsQueued(t, cfg, m)
}

func TestModelsRunOnlyOnDemand(t *testing.T) {
	cfg, m := modelsEnv(t)
	quiet := func(string, ...any) {}
	if err := RunSync(context.Background(), cfg, repoPaths(cfg), false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	assertModelsQueued(t, cfg, m)
	runKitCmd(t, newSummarizeCmd())
	first := m.chats.Load()
	if first == 0 {
		t.Fatal("summarize made no chat call")
	}
	runKitCmd(t, newSummarizeCmd())
	if m.chats.Load() != first {
		t.Fatal("unchanged summaries were regenerated")
	}
	runKitCmd(t, newSummarizeCmd(), "--force")
	if m.chats.Load() <= first {
		t.Fatal("--force did not refresh summaries")
	}
	beforeDocs := m.chats.Load()
	runKitCmd(t, newEnrichmentRunCmd())
	if m.docs.Load() == 0 || m.chats.Load() != beforeDocs {
		t.Fatalf("queue run processed wrong job types: docs=%d chats=%d", m.docs.Load(), m.chats.Load())
	}
	store, _, err := openBranchStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"PublishEvent", "SubscribeEvent"} {
		if err := store.AddNode(context.Background(), &graph.Node{ID: name, Type: graph.NodeFunction, Name: name, QualifiedName: name, FilePath: "models/events.go"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	runKitCmd(t, newLinkCmd())
	if m.chats.Load() != beforeDocs {
		t.Fatal("plain link called a model")
	}
	runKitCmd(t, newLinkCmd(), "--llm")
	if m.chats.Load() <= beforeDocs {
		t.Fatal("link --llm made no chat call")
	}
}

func TestUnchangedSyncDeduplicatesModelJobs(t *testing.T) {
	cfg, m := modelsEnv(t)
	quiet := func(string, ...any) {}
	pending := func() int {
		qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer qs.Close()
		return qs.PendingCount()
	}
	if err := RunSync(context.Background(), cfg, repoPaths(cfg), false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	before := pending()
	if err := RunSync(context.Background(), cfg, repoPaths(cfg), false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	if got := pending(); got != before {
		t.Fatalf("unchanged sync duplicated jobs: %d -> %d", before, got)
	}
	assertModelsQueued(t, cfg, m)
}

func TestFeatureAndDetachedDoNotQueueModels(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	cfg, m := modelsEnv(t)
	r, err := synthrepo.Generate(context.Background(), filepath.Join(t.TempDir(), "repo"), synthrepo.Options{Files: 24, Branches: 2, DiffSizes: []int{5}})
	if err != nil {
		t.Fatal(err)
	}
	oldRoot := cfg.Repositories[0].Path
	cfg.Repositories[0].Path = r.Dir
	configFile := filepath.Join(cfg.ConfigDir, "config.yaml")
	raw, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configFile, []byte(strings.ReplaceAll(string(raw), oldRoot, r.Dir)), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{r.Branches[1], r.MainCommit} {
		command := exec.Command("git", "checkout", "-q", ref)
		command.Dir = r.Dir
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("checkout: %v %s", err, out)
		}
		scope := ref
		if ref == r.MainCommit {
			scope = "HEAD"
		}
		if defaultModelScope([]string{r.Dir}, scope) {
			t.Fatalf("accepted non-default scope %s", scope)
		}
		store, err := embedded.NewBranchStore(filepath.Join(t.TempDir(), "graph.db"), scope, []string{scope, "main"})
		if err != nil {
			t.Fatal(err)
		}
		if err := queueModelWork(context.Background(), cfg, store, []string{r.Dir}); err != nil {
			t.Fatal(err)
		}
		store.Close()
		for _, cmd := range []*cobra.Command{newSummarizeCmd(), newLinkCmd()} {
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			args := []string{}
			if cmd.Use == "link" {
				args = []string{"--llm"}
			}
			cmd.SetArgs(args)
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "default branch") {
				t.Fatalf("%s accepted feature/detached checkout: %v", cmd.Use, err)
			}
		}
	}
	if m.chats.Load() != 0 || m.factories.Load() != 0 {
		t.Fatal("non-default command constructed/called model")
	}
	qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer qs.Close()
	if qs.PendingCount() != 0 {
		t.Fatal("non-default branch queued model work")
	}
}
