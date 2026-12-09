package vectorstore

import (
	kit "github.com/imyousuf/CodeEagle/pkg/kit/vectorstore"
	"path/filepath"
	"testing"
)

func TestChunkMetadataAtomicReplacementAndLegacyJSON(t *testing.T) {
	p, err := OpenBadger(filepath.Join(t.TempDir(), "db"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	chunks := []ChunkEntry{{NodeID: "n", ChunkText: "old", FilePath: "a.go", TextHash: "hash"}, {NodeID: "n", ChunkIndex: 1, ChunkText: "tail", FilePath: "a.go", TextHash: "hash"}}
	if err := p.ReplaceNode("n", chunks, "hash"); err != nil {
		t.Fatal(err)
	}
	got := map[string]kit.ChunkMetadata{}
	if err := p.EachChunkMetadata(func(k string, m kit.ChunkMetadata) { got[k] = m }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["n:0"].FilePath != "a.go" {
		t.Fatalf("metadata %v", got)
	}
	if err := p.ReplaceNode("n", []ChunkEntry{{NodeID: "n", ChunkText: "new", FilePath: "b.go", TextHash: "next"}}, "next"); err != nil {
		t.Fatal(err)
	}
	got = map[string]kit.ChunkMetadata{}
	p.EachChunkMetadata(func(k string, m kit.ChunkMetadata) { got[k] = m })
	if len(got) != 1 || got["n:0"].TextHash != "next" {
		t.Fatalf("replacement %v", got)
	}
	if err := p.DeleteNode("n"); err != nil {
		t.Fatal(err)
	}
	got = map[string]kit.ChunkMetadata{}
	p.EachChunkMetadata(func(k string, m kit.ChunkMetadata) { got[k] = m })
	if len(got) != 0 {
		t.Fatal("orphan metadata")
	}
}

func TestLegacyMetadataBackfillIsBoundedAndHashChecked(t *testing.T) {
	p, err := OpenBadger(filepath.Join(t.TempDir(), "db"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, id := range []string{"a", "b", "c"} {
		if err := p.PutChunk(id+":0", ChunkEntry{NodeID: id, ChunkText: "legacy"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.PutTextHashes(map[string]string{"a": "current", "b": "current", "c": "current"}); err != nil {
		t.Fatal(err)
	}
	keys, next, err := p.MissingMetadata("", 1)
	if err != nil || len(keys) != 1 || next != "a:0" {
		t.Fatalf("bounded keys %v cursor %q err %v", keys, next, err)
	}
	if written, err := p.SetChunkMetadata(keys[0], kit.ChunkMetadata{FilePath: "wrong", TextHash: "obsolete"}); err != nil || written {
		t.Fatalf("moved metadata written=%v err=%v", written, err)
	}
	if written, err := p.SetChunkMetadata(keys[0], kit.ChunkMetadata{FilePath: "a.go", TextHash: "current"}); err != nil || !written {
		t.Fatalf("current metadata written=%v err=%v", written, err)
	}
	keys, next, err = p.MissingMetadata(next, 1)
	if err != nil || len(keys) != 1 || keys[0] != "b:0" || next != "b:0" {
		t.Fatalf("resume %v %q %v", keys, next, err)
	}
	keys, _, err = p.MissingMetadata("", 1)
	if err != nil || len(keys) != 0 {
		t.Fatalf("already upgraded %v %v", keys, err)
	}
}
