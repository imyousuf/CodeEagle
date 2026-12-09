package embedded

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/badgerutil"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func measuredMainHeap(b *testing.B, run func() error) {
	b.Helper()
	runtime.GC()
	var initial runtime.MemStats
	runtime.ReadMemStats(&initial)
	done := make(chan struct{})
	result := make(chan uint64)
	go func() {
		peak := initial.HeapInuse
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapInuse)
			select {
			case <-done:
				result <- peak
				return
			case <-ticker.C:
			}
		}
	}()
	b.StartTimer()
	err := run()
	b.StopTimer()
	close(done)
	b.ReportMetric(float64(<-result), "peak-heap-B")
	if err != nil {
		b.Fatal(err)
	}
}

func benchmarkStore(b *testing.B, opts badger.Options) (*BranchStore, func()) {
	b.Helper()
	db, err := badger.Open(opts)
	if err != nil {
		b.Fatal(err)
	}
	s := &BranchStore{db: db, notify: newNotifications(), layerRuntime: &layerRuntime{}, writeBranch: "main", readBranches: []string{"main"}}
	closed := false
	closeStore := func() {
		if closed {
			return
		}
		closed = true
		if err := s.Close(); err != nil {
			b.Error(err)
		}
	}
	b.Cleanup(closeStore)
	return s, closeStore
}

// Each pair changes just the named control; fixture work is outside sampling.
func BenchmarkMainWriterProfile(b *testing.B) {
	for _, bounded := range []bool{false, true} {
		name := "previous"
		if bounded {
			name = "bounded"
		}
		b.Run(name, func(b *testing.B) {
			for range b.N {
				b.StopTimer()
				opts := badgerutil.TunedOptions(b.TempDir(), badgerutil.DBRolePrimary)
				if bounded {
					opts = graphWriterOptions(opts.Dir)
				}
				s, closeStore := benchmarkStore(b, opts)
				batch := benchmarkMainFiles()
				measuredMainHeap(b, func() error { return s.PublishMain(context.Background(), batch) })
				closeStore()
			}
		})
	}
}

func benchmarkMainFiles() MainBatch {
	batch := MainBatch{}
	for i := 0; i < 30000; i++ {
		path := fmt.Sprintf("p/f%d.go", i)
		batch.Files = append(batch.Files, FileReplacement{Path: path, Nodes: []*graph.Node{
			{ID: path, FilePath: path, Name: path, Type: graph.NodeFunction, Properties: map[string]string{"text": strings.Repeat("payload ", 128)}},
		}})
	}
	return batch
}

func BenchmarkMainSoftLimit(b *testing.B) {
	for _, limit := range []int64{1 << 62, 4 << 30} {
		name := "unlimited"
		if limit == 4<<30 {
			name = "4GiB"
		}
		b.Run(name, func(b *testing.B) {
			for range b.N {
				b.StopTimer()
				s, closeStore := benchmarkStore(b, graphWriterOptions(b.TempDir()))
				batch := benchmarkMainFiles()
				previous := debug.SetMemoryLimit(limit)
				measuredMainHeap(b, func() error { return s.PublishMain(context.Background(), batch) })
				debug.SetMemoryLimit(previous)
				closeStore()
			}
		})
	}
}

func BenchmarkMainPreparation(b *testing.B) {
	for _, streaming := range []bool{false, true} {
		b.Run(fmt.Sprintf("streaming%t", streaming), func(b *testing.B) {
			for range b.N {
				b.StopTimer()
				s, closeStore := benchmarkStore(b, graphWriterOptions(b.TempDir()))
				m := layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: "repo"}, Files: map[string]layers.File{}}
				for _, f := range benchmarkMainFiles().Files {
					file := layers.File{Blob: "blob", ParserVersion: "test/v1", ConfigHash: "config"}
					m.Files[f.Path] = file
					if err := s.LayerStorage().Cache().Put(context.Background(), layers.CacheKey(m.Metadata, f.Path, file), &parsecache.Entry{FilePath: f.Path, Nodes: f.Nodes}); err != nil {
						b.Fatal(err)
					}
				}
				var batch MainBatch
				measuredMainHeap(b, func() error {
					var err error
					batch, err = s.prepareMain(context.Background(), m, streaming)
					return err
				})
				runtime.GC()
				var held runtime.MemStats
				runtime.ReadMemStats(&held)
				b.ReportMetric(float64(held.HeapInuse), "retained-heap-B")
				runtime.KeepAlive(batch)
				closeStore()
			}
		})
	}
}

func BenchmarkMainReplayBytes(b *testing.B) {
	for _, limit := range []int{int(^uint(0) >> 1), 1 << 20} {
		name := "operationsOnly"
		if limit == 1<<20 {
			name = "oneMiB"
		}
		b.Run(name, func(b *testing.B) {
			for range b.N {
				b.StopTimer()
				opts := graphWriterOptions(b.TempDir()).WithValueThreshold(16 << 10)
				s, closeStore := benchmarkStore(b, opts)
				// Values exceed the value-log threshold, so Badger's own byte estimate
				// alone would permit a transaction retaining hundreds of MiB.
				for i := 0; i < 2048; i++ {
					data := encodeJournal(fileMutation{key: []byte(fmt.Sprintf("bench-%d", i)), value: []byte(strings.Repeat("v", 64<<10))})
					if err := s.db.Update(func(txn *badger.Txn) error { return txn.Set(journalKey("main", i), data) }); err != nil {
						b.Fatal(err)
					}
				}
				if err := s.savePublication(Publication{Total: 2048}); err != nil {
					b.Fatal(err)
				}
				measuredMainHeap(b, func() error { return s.resumeMainWithByteLimit(context.Background(), 4096, limit) })
				closeStore()
			}
		})
	}
}

func TestReplayByteBound(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	batch := MainBatch{}
	for i := 0; i < 30; i++ {
		id := fmt.Sprint(i)
		batch.Files = append(batch.Files, FileReplacement{Path: id, Nodes: []*graph.Node{{ID: id, FilePath: id, Name: id, Type: graph.NodeFunction, DocComment: strings.Repeat("x", 128<<10)}}})
	}
	previous, chunks := 0, 0
	stop := s.OnCommitted(func(NodeChange) {
		p, err := s.Publishing(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if p == nil {
			return
		}
		bytes := 0
		err = s.db.View(func(txn *badger.Txn) error {
			for i := previous; i < p.Next; i++ {
				item, err := txn.Get(journalKey("main", p.journalIndex(i)))
				if err != nil {
					return err
				}
				data, err := item.ValueCopy(nil)
				if err != nil {
					return err
				}
				m, err := decodeJournal(data)
				if err != nil {
					return err
				}
				bytes += len(m.key) + len(m.value) + 64
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if bytes > 1<<20 {
			t.Fatalf("chunk retained %d bytes", bytes)
		}
		previous = p.Next
		chunks++
	})
	defer stop()
	if err := s.PublishMain(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if chunks < 4 {
		t.Fatalf("only %d chunks", chunks)
	}
}
