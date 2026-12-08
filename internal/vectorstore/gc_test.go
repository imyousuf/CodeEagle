package vectorstore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"testing"
)

func TestEmbeddingGCPreservesLiveChunk(t *testing.T) {
	root := t.TempDir()
	p, err := OpenBadger(filepath.Join(root, "db"), filepath.Join(root, "idx"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	hash := func(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }
	for _, text := range []string{"live", "orphan"} {
		if err := p.CacheEmbedding("model", 1, hash(text), []float32{1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.PutChunk("node:0", ChunkEntry{NodeID: "node", ChunkText: "live"}); err != nil {
		t.Fatal(err)
	}
	_, n, err := p.SweepEmbeddingCache(context.Background(), nil, 10)
	if err != nil || n != 1 {
		t.Fatalf("sweep %d %v", n, err)
	}
	if _, err := p.CachedEmbedding("model", 1, hash("live")); err != nil {
		t.Fatal("live cache removed", err)
	}
	if _, err := p.CachedEmbedding("model", 1, hash("orphan")); err == nil {
		t.Fatal("orphan retained")
	}
}
