package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/python"
	"github.com/imyousuf/CodeEagle/internal/parser/typescript"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Frozen pre-streaming implementation serves as the byte-level oracle.
func (s *BranchStore) publishWhole(ctx context.Context, b MainBatch) error {
	unlock := s.lockNotifications()
	defer unlock()
	if err := s.resumeMain(ctx, 0); err != nil {
		return err
	}
	txn := s.db.NewTransaction(true)
	defer txn.Discard()
	var deletes, sets []fileMutation
	for _, f := range b.Files {
		ms, err := s.fileMutations(ctx, txn, f.Path, f.Nodes, f.Edges, f.References...)
		if err != nil {
			return err
		}
		for _, m := range ms {
			if m.remove {
				deletes = append(deletes, m)
			} else {
				sets = append(sets, m)
			}
		}
	}
	shared, err := s.sharedMutations(ctx, txn, b.Shared)
	if err != nil {
		return err
	}
	ms := append(deletes, sets...)
	ms = append(ms, shared...)
	sharedEdges, err := s.sharedEdgeMutations(ctx, txn, b.SharedEdges)
	if err != nil {
		return err
	}
	ms = append(ms, sharedEdges...)
	linked, err := s.linkMutations(ctx, txn, b.Linked)
	if err != nil {
		return err
	}
	ms = append(ms, linked...)
	for _, m := range b.Inventory {
		if !strings.HasPrefix(string(m.Key), "mi\x00") && !strings.HasPrefix(string(m.Key), "mf\x00") {
			return errors.New("invalid main inventory mutation")
		}
		ms = append(ms, fileMutation{key: m.Key, value: m.Value, remove: m.Remove})
	}
	if err := s.bumpGeneration(txn); err != nil {
		return err
	}
	for _, m := range ms {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = m.apply(txn); err != nil {
			break
		}
	}
	if err == nil && (b.ChunkOperations <= 0 || len(ms) <= b.ChunkOperations) {
		return s.commitNotified(txn, ms)
	}
	if err != nil && !errors.Is(err, badger.ErrTxnTooBig) {
		return err
	}
	txn.Discard()
	p := Publication{Preparing: true, Total: len(ms)}
	if err := s.savePublication(p); err != nil {
		return err
	}
	// Intent records are immutable. An interrupted preparation has not changed
	// main and is discarded on resume; only a complete ready journal is applied.
	for i, m := range ms {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := json.Marshal(journalMutation{Key: m.key, Value: m.value, Remove: m.remove})
		if err != nil {
			return err
		}
		if err := s.db.Update(func(txn *badger.Txn) error { return txn.Set(journalKey(s.writeBranch, i), data) }); err != nil {
			return err
		}
	}
	p.Preparing = false
	if err := s.savePublication(p); err != nil {
		return err
	}
	return s.resumeMain(ctx, b.ChunkOperations)
}

func TestStreamingPreparationBytes(t *testing.T) {
	ctx := context.Background()
	var outputs []map[string]string
	for _, streaming := range []bool{false, true} {
		s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
		if err != nil {
			t.Fatal(err)
		}
		m, _ := siteReferenceFixture(t, s, "main")
		cache := s.LayerStorage().Cache()
		key := layers.CacheKey(m.Metadata, "p/caller.go", m.Files["p/caller.go"])
		entry, hit, err := cache.Get(ctx, key)
		if err != nil || !hit {
			t.Fatalf("fixture artifact: %v", err)
		}
		pkg := &graph.Node{ID: "pkg", Name: "p", FilePath: "p", Type: graph.NodePackage}
		dir := &graph.Node{ID: "dir", Name: "p", FilePath: "p", Type: graph.NodeDirectory}
		structural := &graph.Edge{ID: "pkg-dir", SourceID: "pkg", TargetID: "dir", Type: graph.EdgeContains}
		entry.Nodes = append(entry.Nodes, pkg, dir)
		entry.Edges = append(entry.Edges, structural)
		if err := cache.Put(ctx, key, entry); err != nil {
			t.Fatal(err)
		}
		m.Files["p/other.go"] = m.Files["p/caller.go"]
		if err := cache.Put(ctx, layers.CacheKey(m.Metadata, "p/other.go", m.Files["p/other.go"]), &parsecache.Entry{
			FilePath: "p/other.go", Nodes: []*graph.Node{pkg, dir, {ID: "other", Name: "Other", FilePath: "p/other.go", Type: graph.NodeFunction}},
			Edges: []*graph.Edge{structural},
		}); err != nil {
			t.Fatal(err)
		}
		b, err := s.prepareMain(ctx, m, streaming)
		if err != nil {
			t.Fatal(err)
		}
		if streaming && (len(b.Files[0].Nodes) != 0 || b.loadFile == nil) {
			t.Fatal("stream retained file data")
		}
		if err := s.PublishMain(ctx, b); err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, databaseBytes(t, s))
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(outputs[0], outputs[1]) {
		t.Fatal("streaming preparation changed bytes")
	}
}

func TestPreparingPublicationDiscard(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before := databaseBytes(t, s)
	b := MainBatch{Files: []FileReplacement{
		{Path: "a.go", Nodes: []*graph.Node{{ID: "a", Name: "a", Type: graph.NodeFunction, FilePath: "a.go"}}},
		{Path: "bad.go", Nodes: []*graph.Node{nil}},
	}}
	// Force durable intent chunks before the invalid final file.
	b.Files = b.Files[:1]
	for i := 0; i < 600; i++ {
		path := fmt.Sprintf("file%d.go", i)
		b.Files = append(b.Files, FileReplacement{Path: path, Nodes: []*graph.Node{{ID: path, Name: path, Type: graph.NodeFunction, FilePath: path}}})
	}
	b.Files = append(b.Files, FileReplacement{Path: "bad.go", Nodes: []*graph.Node{nil}})
	if err := s.PublishMain(ctx, b); err == nil {
		t.Fatal("accepted invalid file")
	}
	if err := s.ResumeMain(ctx); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, databaseBytes(t, s)) {
		t.Fatal("preparation changed main or left journal rows")
	}
}

func TestPublishMainTinyTransactions(t *testing.T) {
	ctx := context.Background()
	scope := strings.Repeat("scope", 40)
	s, err := OpenLimitedStore(t.TempDir(), scope, []string{scope})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	batch := MainBatch{}
	for i := 0; i < 500; i++ {
		path := fmt.Sprintf("file%d.go", i)
		batch.Files = append(batch.Files, FileReplacement{Path: path, Nodes: []*graph.Node{
			{ID: path, Name: path, FilePath: path, Type: graph.NodeFunction},
		}})
	}
	if err := s.PublishMain(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if gen, err := s.Generation(ctx); err != nil || gen != 1 {
		t.Fatalf("generation %d: %v", gen, err)
	}
	for key := range databaseBytes(t, s) {
		if strings.HasPrefix(key, "publication") {
			t.Fatalf("journal row left: %q", key)
		}
	}
	for _, f := range batch.Files {
		if _, err := s.GetNode(ctx, f.Path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGraphWriterBounds(t *testing.T) {
	opts := graphWriterOptions(t.TempDir())
	if opts.MemTableSize > 16<<20 || opts.NumMemtables > 3 || opts.NumCompactors > 2 ||
		opts.BlockCacheSize > 64<<20 || opts.IndexCacheSize > 64<<20 ||
		opts.BaseTableSize > 4<<20 || opts.TableSizeMultiplier != 1 {
		t.Fatalf("unbounded graph writer: %+v", opts)
	}
}

func TestJournalFormats(t *testing.T) {
	for _, remove := range []bool{false, true} {
		want := fileMutation{key: []byte("key\x00\xff"), value: []byte("value\x00\xff"), remove: remove}
		legacy, err := json.Marshal(journalMutation{Key: want.key, Value: want.value, Remove: remove})
		if err != nil {
			t.Fatal(err)
		}
		for _, data := range [][]byte{legacy, encodeJournal(want)} {
			got, err := decodeJournal(data)
			if err != nil || !reflect.DeepEqual(want, got) {
				t.Fatalf("round trip: %+v %v", got, err)
			}
		}
	}
	for _, data := range [][]byte{nil, {1}, {1, 0, 0, 0, 0, 8}, {1, 2, 0, 0, 0, 0}} {
		if _, err := decodeJournal(data); err == nil {
			t.Fatalf("accepted malformed journal: %v", data)
		}
	}
}

func BenchmarkJournalEncoding(b *testing.B) {
	m := fileMutation{key: []byte(strings.Repeat("k", 100)), value: []byte(strings.Repeat("node payload ", 500))}
	for _, compact := range []bool{false, true} {
		name := "json"
		if compact {
			name = "binary"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				var data []byte
				var err error
				if compact {
					data = encodeJournal(m)
				} else {
					data, err = json.Marshal(journalMutation{Key: m.key, Value: m.value})
				}
				if err != nil {
					b.Fatal(err)
				}
				if _, err := decodeJournal(data); err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(len(data)), "journal-B/op")
			}
		})
	}
}

// A deterministic 30k-file synthetic publication isolates the measured phase
// from parser/linker costs. Compare the frozen whole-plan baseline with streaming.
// Run with -run '^$' -bench BenchmarkPublishMainHeap -benchtime=1x.
func BenchmarkPublishMainHeap(b *testing.B) {
	benchmarkPublicationHeap(b, func(b *testing.B) MainBatch {
		batch := MainBatch{}
		for i := 0; i < 30000; i++ {
			path := fmt.Sprintf("pkg%03d/file%05d.go", i%100, i)
			f := FileReplacement{Path: path}
			for j := 0; j < 4; j++ {
				id := fmt.Sprintf("n%d-%d", i, j)
				f.Nodes = append(f.Nodes, &graph.Node{ID: id, Name: id, FilePath: path, Type: graph.NodeFunction, Properties: map[string]string{"signature": "func " + id + "(arg string) error"}})
				if j > 0 {
					f.Edges = append(f.Edges, &graph.Edge{ID: "e" + id, SourceID: id, TargetID: fmt.Sprintf("n%d-0", i), Type: graph.EdgeCalls})
				}
			}
			batch.Files = append(batch.Files, f)
		}

		return batch
	})
}

// BenchmarkPublishMainSynthrepoHeap uses real Go/Python/TypeScript parser
// output from ~30k synthrepo source files. Fixture creation and parsing are
// outside the sampled/timed publication; no profiles or results are persisted.
func BenchmarkPublishMainSynthrepoHeap(b *testing.B) {
	repo, err := synthrepo.Generate(context.Background(), b.TempDir(), synthrepo.Options{Files: 30000, Packages: 30, History: 1, Seed: 42})
	if err != nil {
		b.Fatal(err)
	}
	parsers := map[string]parser.Parser{".go": golang.NewParser(), ".py": python.NewParser(), ".ts": typescript.NewParser()}
	benchmarkPublicationHeap(b, func(b *testing.B) MainBatch {
		batch := MainBatch{}
		for _, path := range repo.Sources {
			data, err := os.ReadFile(filepath.Join(repo.Dir, path))
			if err != nil {
				b.Fatal(err)
			}
			result, err := parsers[filepath.Ext(path)].ParseFile(path, data)
			if err != nil {
				b.Fatal(err)
			}
			batch.Files = append(batch.Files, FileReplacement{Path: path, Nodes: result.Nodes, Edges: result.Edges})
		}
		return batch
	})
}

func benchmarkPublicationHeap(b *testing.B, makeBatch func(*testing.B) MainBatch) {
	for _, whole := range []bool{true, false} {
		name := "chunked"
		if whole {
			name = "whole"
		}
		b.Run(name, func(b *testing.B) {
			for range b.N {
				b.StopTimer()
				s, err := NewBranchStore(b.TempDir(), "main", []string{"main"})
				if err != nil {
					b.Fatal(err)
				}
				batch := makeBatch(b)
				runtime.GC()
				var stats runtime.MemStats
				runtime.ReadMemStats(&stats)
				base := stats.HeapInuse
				done := make(chan struct{})
				peaks := make(chan uint64)
				go func() {
					ticker := time.NewTicker(5 * time.Millisecond)
					defer ticker.Stop()
					peak := base
					for {
						runtime.ReadMemStats(&stats)
						peak = max(peak, stats.HeapInuse)
						select {
						case <-done:
							peaks <- peak
							return
						case <-ticker.C:
						}
					}
				}()
				b.StartTimer()
				if whole {
					err = s.publishWhole(context.Background(), batch)
				} else {
					err = s.PublishMain(context.Background(), batch)
				}
				b.StopTimer()
				close(done)
				peak := <-peaks
				b.ReportMetric(float64(peak), "peak-heap-B")
				b.ReportMetric(float64(peak-base), "extra-heap-B")
				if err != nil {
					b.Fatal(err)
				}
				if err := s.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func databaseBytes(t *testing.T, s *BranchStore) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			item := it.Item()
			if err := item.Value(func(v []byte) error { out[string(item.Key())] = string(v); return nil }); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPublishChunkBytes(t *testing.T) {
	ctx := context.Background()
	stores := make([]*BranchStore, 2)
	for i := range stores {
		s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		stores[i] = s
	}
	node := func(id string) *graph.Node {
		return &graph.Node{ID: id, Name: id, FilePath: id + ".go", Type: graph.NodeFunction}
	}
	batch := MainBatch{Files: []FileReplacement{
		{Path: "a.go", Nodes: []*graph.Node{node("a")}, Edges: []*graph.Edge{{ID: "ab", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls}}},
		{Path: "b.go", Nodes: []*graph.Node{node("b")}},
	}}
	batch.Shared = map[string][]*graph.Node{
		"a.go": {{ID: "pkg", Name: "p", Type: graph.NodePackage}},
		"b.go": {{ID: "pkg", Name: "p", Type: graph.NodePackage}},
	}
	batch.Linked = map[string][]*graph.Edge{"a.go": {
		{ID: "linked", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls, Properties: map[string]string{"linker_lane": "foreground"}},
	}}
	batch.Inventory = []layers.Mutation{{Key: []byte("mi\x00repo\x00"), Value: []byte("old")}}
	for _, s := range stores {
		if err := s.PublishMain(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	batch.Files[0].Nodes[0].Name = "changed"
	batch.Shared["a.go"] = nil
	batch.Inventory[0].Value = []byte("new")
	if err := stores[0].publishWhole(ctx, batch); err != nil {
		t.Fatal(err)
	}
	batch.ChunkOperations = 1
	before, _ := stores[1].Generation(ctx)
	stop := stores[1].OnCommitted(func(NodeChange) {
		p, err := stores[1].Publishing(ctx)
		if err != nil {
			t.Fatal(err)
		}
		gen, _ := stores[1].Generation(ctx)
		if p != nil && gen != before {
			t.Errorf("generation advanced during publication: %d -> %d", before, gen)
		}
	})
	defer stop()
	if err := stores[1].PublishMain(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(databaseBytes(t, stores[0]), databaseBytes(t, stores[1])) {
		t.Fatal("chunked database differs from whole publication")
	}
}
