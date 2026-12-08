package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitvectorstore "github.com/imyousuf/CodeEagle/pkg/kit/vectorstore"
)

type recordingVectorEmbedder struct {
	bagOfWordsEmbedder
	calls atomic.Int32
}

func (e *recordingVectorEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(int32(len(texts)))
	return e.bagOfWordsEmbedder.Embed(ctx, texts)
}

func TestSyncVectorsPreservesUnchangedTextAndDeletionOnlySync(t *testing.T) {
	kitGoldenEnv(t)
	dir := t.TempDir()
	g, err := embedded.NewBranchStore(filepath.Join(dir, "graph.db"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	e := &recordingVectorEmbedder{bagOfWordsEmbedder: bagOfWordsEmbedder{model: "bow-64"}}
	embedding.RegisterProvider("vector-recording", func(embedding.Config) (embedding.Provider, error) { return e, nil })
	cfg := &config.Config{ConfigDir: dir}
	cfg.Agents.EmbeddingProvider = "vector-recording"
	n := &graph.Node{ID: "function", Type: graph.NodeFunction, Name: "Hello", FilePath: "main.go", Signature: "func Hello()"}
	ctx := context.Background()
	if err := g.AddNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	vs, err := openVectorStore(cfg, g, "main", nil)
	if err != nil || vs == nil {
		t.Fatalf("open: %v", err)
	}
	defer vs.Close()
	quiet := func(string, ...any) {}
	if err := syncVectorIndex(vs, cfg, false, g, []string{"main.go"}, quiet); err != nil {
		t.Fatal(err)
	}
	before := e.calls.Load()
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(vectorIndexPath(cfg), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	copy := *n
	copy.Properties = map[string]string{"content_hash": "body changed, public text unchanged"}
	g.UpdateNode(ctx, &copy)
	if err := syncVectorIndex(vs, cfg, false, g, []string{"main.go"}, quiet); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(vectorIndexPath(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if e.calls.Load() != before || !info.ModTime().Equal(stamp) {
		t.Fatalf("unchanged embedded text was evicted/re-saved: calls %d->%d mtime=%v", before, e.calls.Load(), info.ModTime())
	}
	g.DeleteNode(ctx, n.ID)
	if err := syncVectorIndex(vs, cfg, false, g, nil, quiet); err != nil {
		t.Fatal(err)
	}
	if vs.Len() != 0 {
		t.Fatal("deletion-only sync left stale vectors")
	}
	g.AddNode(ctx, n)
	if err := syncVectorIndex(vs, cfg, false, g, []string{"main.go"}, quiet); err != nil {
		t.Fatal(err)
	}
	if e.calls.Load() != before {
		t.Fatal("restored content missed embedding cache")
	}
}

func TestFeatureScopeDoesNotOpenVectorWriter(t *testing.T) {
	dir := t.TempDir()
	g, err := embedded.NewBranchStore(filepath.Join(dir, "graph.db"), "feature", []string{"feature", "main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	cfg := &config.Config{ConfigDir: dir}
	cfg.Agents.EmbeddingProvider = "must-not-be-detected"
	vs, err := openVectorStore(cfg, g, "feature", nil)
	if err != nil || vs != nil {
		t.Fatalf("non-default scope opened/detected a writer: %v", err)
	}
	if _, err := os.Stat(vectorDBPath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("branch created vec.db: %v", err)
	}
}

// TestVectorCacheGoldenExtension constructs ONLY the new cache rows from the
// already-pinned chunk text, retaining every pre-existing line verbatim.
func TestVectorCacheGoldenExtension(t *testing.T) {
	path := filepath.Join("testdata", "kit_golden", "golden", "vector.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := make(map[string]string)
	type record struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	var chunks []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var r record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		lines[r.Key] = line
		if strings.HasPrefix(r.Key, "chunk:") {
			var c kitvectorstore.ChunkEntry
			if err := json.Unmarshal(r.Value, &c); err != nil {
				t.Fatal(err)
			}
			chunks = append(chunks, c.ChunkText)
		}
	}
	e := bagOfWordsEmbedder{model: "bow-64"}
	model, _ := json.Marshal([]string{e.Name(), e.ModelName(), ""})
	vectors, err := e.Embed(context.Background(), chunks)
	if err != nil {
		t.Fatal(err)
	}
	for i, text := range chunks {
		key := kitvectorstore.EmbeddingCacheKey(string(model), e.Dimensions(), fmt.Sprintf("%x", sha256.Sum256([]byte(text))))
		value, err := json.Marshal(vectors[i])
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(map[string]any{"key": key, "value": string(value)})
		if old, ok := lines[key]; ok && old != string(encoded) {
			t.Fatalf("existing cache golden differs: %s", key)
		}
		lines[key] = string(encoded)
	}
	keys := make([]string, 0, len(lines))
	for key := range lines {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out strings.Builder
	for _, key := range keys {
		out.WriteString(lines[key])
		out.WriteByte('\n')
	}
	if os.Getenv("ADD_VECTOR_CACHE_GOLDEN") == "1" {
		if err := os.WriteFile(path, []byte(out.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out.String() != string(raw) && os.Getenv("ADD_VECTOR_CACHE_GOLDEN") != "1" {
		t.Fatal("vector golden lacks additive cache rows (ADD_VECTOR_CACHE_GOLDEN=1)")
	}
}
