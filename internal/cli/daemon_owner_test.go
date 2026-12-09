package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/cli/codeverbs"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestOwnerSession(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{ConfigDir: root, Graph: config.GraphConfig{DBPath: filepath.Join(root, "db")}}
	owner, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ctx := context.Background()
	entered, finish := make(chan struct{}), make(chan struct{})
	var finishOnce sync.Once
	unblock := func() { finishOnce.Do(func() { close(finish) }) }
	defer unblock()
	owner.index = func(ctx context.Context, cfg *config.Config, _ []string) error {
		store, _, err := ownerSyncStore(ctx, cfg, nil)
		if err != nil {
			return err
		}
		defer store.Close()
		close(entered)
		<-finish
		return store.AddNode(ctx, &graph.Node{ID: "node", Name: "Visible", Type: graph.NodeFunction})
	}
	if err := owner.serve(ctx); err != nil {
		t.Fatal(err)
	}
	client, err := daemon.Discover(cfg.Graph.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := client.Call(ctx, daemon.Request{Operation: "index"}); done <- err }()
	<-entered
	// A running index request does not serialize graph readers.
	response, err := client.Call(ctx, daemon.Request{Operation: "status"})
	if err != nil {
		t.Fatal(err)
	}
	var stats graph.GraphStats
	if err := json.Unmarshal(response.Payload, &stats); err != nil {
		t.Fatal(err)
	}
	if stats.NodeCount != 0 {
		t.Fatalf("unexpected nodes: %d", stats.NodeCount)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	remote := &daemon.GraphClient{Client: client}
	nodes, err := remote.QueryNodes(ctx, graph.NodeFilter{NameMatch: func(name string) bool { return name == "Visible" }})
	if err != nil || len(nodes) != 1 {
		t.Fatalf("remote query: %+v %v", nodes, err)
	}
	if err := remote.DeleteNode(ctx, "node"); !errors.Is(err, daemon.ErrReadOnly) {
		t.Fatal(err)
	}
	alias := *cfg
	alias.ConfigDir = filepath.Join(root, "another-config")
	if second, err := openDaemonOwner(&alias); !errors.Is(err, daemon.ErrOwned) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("second config owner: %v", err)
	}
	owner.Close()
	// Owner shutdown releases both Badger and daemon.lock in the right order.
	reopened, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
}

// Exercise the scheduler, view acquisition and response stamping through the
// real socket, rather than timing only the underlying graph search.
func TestSymbolSocketFreshWorktree(t *testing.T) {
	t.Setenv("CODEEAGLE_TIMINGS", "1")
	ctx := context.Background()
	root := t.TempDir()
	repo, err := synthrepo.Generate(ctx, filepath.Join(root, "repo"), synthrepo.Options{Files: 1024, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Dir, "probe.go"), []byte("package probe\nfunc SocketTarget() {}\nfunc SocketCaller() { SocketTarget() }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// The fixture helper runs Git only in this disposable repository.
	cmdGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "commit.gpgsign=false", "-c", "user.name=Socket test", "-c", "user.email=socket@example.invalid"}, args...)...)
		cmd.Dir = repo.Dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
	}
	cmdGit("add", "probe.go")
	cmdGit("commit", "-qm", "socket probe")
	pin, err := repo.Worktree(ctx, "pin", "main", true)
	if err != nil {
		t.Fatal(err)
	}
	pinHead := func() string {
		cmd := exec.Command("git", "rev-parse", "HEAD")
		cmd.Dir = pin
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}()
	// The default main advances beyond the pin. Every detached copy now
	// has the same genuine, non-empty Go overlay rather than an empty layer.
	for _, path := range append(append([]string{}, repo.Sources...), "probe.go") {
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		full := filepath.Join(repo.Dir, path)
		body, err := os.ReadFile(full)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, append([]byte("// main advanced\n"), body...), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmdGit("add", "-A")
	cmdGit("commit", "-qm", "advance main past pin")
	embedding.RegisterProvider("socket-offline", func(embedding.Config) (embedding.Provider, error) { return postingsEmbedder{}, nil })
	docs.RegisterProvider("socket-offline", func(docs.Config) (docs.Provider, error) { return nil, nil })
	cfg := &config.Config{ConfigDir: filepath.Join(root, "cfg"), Repositories: []config.RepositoryConfig{{Path: pin}}}
	cfg.Graph.DBPath = filepath.Join(root, "db")
	if err := os.MkdirAll(cfg.ConfigDir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg.Watch.Exclude = []string{".git", "**/.git/**"}
	cfg.Docs.Provider = "socket-offline"
	cfg.Agents.EmbeddingProvider = "socket-offline"
	off := false
	cfg.Relations.Enabled = &off
	quiet := func(string, ...any) {}
	mainCfg := *cfg
	mainCfg.Repositories = []config.RepositoryConfig{{Path: repo.Dir}}
	if err := RunSync(ctx, &mainCfg, repoPaths(&mainCfg), false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	owner, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	owner.vectors, err = openVectorStore(&mainCfg, owner.graph.View("main", []string{"main"}), "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if loaded, err := owner.vectors.Load(); err != nil || !loaded {
		t.Fatal(err)
	}
	if err := owner.serve(ctx); err != nil {
		t.Fatal(err)
	}
	client, err := daemon.Discover(cfg.Graph.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	call := func(root, method string) time.Duration {
		payload, _ := json.Marshal(search.SymbolRequest{Method: method, Name: "SocketTarget", Limit: 20})
		start := time.Now()
		reply, err := client.Call(ctx, daemon.Request{Operation: method, ViewRoot: root, Payload: payload})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		var result search.SymbolResult
		if err := json.Unmarshal(reply.Payload, &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Results) != 1 {
			t.Fatalf("%s: %+v", method, result)
		}
		if method == "callers" && (result.Results[0].Name != "SocketCaller" || len(result.Results[0].Lines) != 1 || result.Results[0].Lines[0] != 3) {
			t.Fatalf("bad call evidence: %+v", result)
		}
		if method == "callers" {
			remote := &daemon.GraphClient{Client: client, ViewRoot: root}
			es, err := remote.GetEdges(ctx, result.Results[0].TargetID, graph.EdgeCalls)
			if err != nil {
				t.Fatal(err)
			}
			id, err := gitutil.ResolveIdentity(root)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, e := range es {
				if e.SourceID == result.Results[0].ID {
					found = true
					if e.Properties[graph.PropGraphSource] != id.CommittedScope() {
						t.Fatalf("cached provenance: %v want %s", e.Properties, id.CommittedScope())
					}
				}
			}
			if !found {
				t.Fatal("missing cached call edge")
			}
		}
		return elapsed
	}
	call(pin, "callers")
	warm := call(pin, "callers")
	var overhead []time.Duration
	for i := 0; i < 3; i++ {
		dir, err := repo.Worktree(ctx, fmt.Sprintf("first%d", i), pinHead, true)
		if err != nil {
			t.Fatal(err)
		}
		total := call(dir, "callers")
		t.Logf("fresh=%d first_callers=%s warm_pin=%s", i, total, warm)
		split, err := repo.Worktree(ctx, fmt.Sprintf("split%d", i), pinHead, true)
		if err != nil {
			t.Fatal(err)
		}
		acquire := call(split, "find_symbol")
		before := owner.graph.ResolutionCacheStats()
		resolve := call(split, "callers")
		after := owner.graph.ResolutionCacheStats()
		// At most the cheap per-view cache entry may build: the equivalent
		// content was resolved by the original pin, regardless of ViewID.
		if after.Builds-before.Builds > 1 {
			t.Fatalf("equivalent pin rebuilt resolver: before=%+v after=%+v", before, after)
		}
		t.Logf("cache=%+v", after)
		overhead = append(overhead, resolve-warm)
		t.Logf("split=%d acquisition=%s post_acquisition_callers=%s", i, acquire, resolve)
	}
	sort.Slice(overhead, func(i, j int) bool { return overhead[i] < overhead[j] })
	if overhead[1] > warm/5+50*time.Millisecond {
		t.Fatalf("median cold callers overhead %s vs warm %s", overhead[1], warm)
	}
	// Measure a genuinely new overlay as well: it must build, not reuse
	// unrelated pin results. This additional function has no SocketTarget call.
	newDir, err := repo.Worktree(ctx, "unseen", pinHead, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "unseen.go"), []byte("package probe\nfunc Unseen() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	before := owner.graph.ResolutionCacheStats()
	t.Logf("new_overlay_first_callers=%s", call(newDir, "callers"))
	after := owner.graph.ResolutionCacheStats()
	if after.Builds-before.Builds < 2 {
		t.Fatalf("new artifact reused old resolution: before=%+v after=%+v", before, after)
	}
}

// whereMarkEmbedder puts the query "secret hatch" next to a node whose name
// shares none of those words, so only the vector list can surface it.
type whereMarkEmbedder struct{}

func (whereMarkEmbedder) Dimensions() int   { return 4 }
func (whereMarkEmbedder) Name() string      { return "where-mark" }
func (whereMarkEmbedder) ModelName() string { return "mark" }
func (whereMarkEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = whereMarkVector(text, false)
	}
	return out, nil
}
func (whereMarkEmbedder) EmbedQuery(_ context.Context, text string) ([]float32, error) {
	return whereMarkVector(text, true), nil
}
func whereMarkVector(text string, query bool) []float32 {
	if query && strings.Contains(text, "secret hatch") {
		return []float32{1, 0, 0, 0}
	}
	if strings.Contains(text, "HiddenDoor") {
		return []float32{1, 0, 0, 0}
	}
	return []float32{0, 1, 0, 0}
}

func TestWhereOwnerPassesVectorHandle(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg := &config.Config{ConfigDir: root, Graph: config.GraphConfig{DBPath: filepath.Join(root, "db")}}
	owner, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	for _, n := range []*graph.Node{
		{ID: "secret", Type: graph.NodeFunction, Name: "SecretHatch", FilePath: "internal/cli/secret.go", Line: 4, DocComment: "opens the secret hatch"},
		{ID: "hidden", Type: graph.NodeFunction, Name: "HiddenDoor", FilePath: "internal/cli/hidden.go", Line: 9, DocComment: "HiddenDoor marker"},
	} {
		if err := owner.graph.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	ask, err := json.Marshal(codeverbs.WhereRequest{Question: "where is the secret hatch"})
	if err != nil {
		t.Fatal(err)
	}
	text := ownerWhere(t, ctx, owner, ask)
	if strings.Contains(text, "HiddenDoor") {
		t.Fatalf("no index should stay on keywords:\n%s", text)
	}
	if !strings.Contains(text, "SecretHatch") {
		t.Fatalf("keyword hit missing before vectors:\n%s", text)
	}
	vs, err := vectorstore.New(owner.graph, whereMarkEmbedder{}, owner.graph.WriteBranch(), filepath.Join(root, "vec.idx"), filepath.Join(root, "vec.db"))
	if err != nil {
		t.Fatal(err)
	}
	owner.vectors = vs
	if err := vs.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	text = ownerWhere(t, ctx, owner, ask)
	if !strings.Contains(text, "HiddenDoor") || !strings.Contains(text, "SecretHatch") {
		t.Fatalf("owner where did not fuse the vector handle:\n%s", text)
	}
}

func ownerWhere(t *testing.T, ctx context.Context, owner *daemonOwner, payload []byte) string {
	t.Helper()
	reply, err := owner.handle(ctx, daemon.Request{Operation: "where", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	var result codeverbs.WhereResult
	if err := json.Unmarshal(reply.Payload, &result); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, h := range result.Hits {
		fmt.Fprintf(&b, "%s %s\n", h.FilePath, h.Name)
	}
	return b.String()
}
