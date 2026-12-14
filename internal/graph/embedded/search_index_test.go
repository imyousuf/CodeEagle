package embedded

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"io/fs"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSearchBackfillLargeNodeLimitedTxn(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil).WithMemTableSize(1 << 20).WithValueThreshold(16 << 10))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var doc strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&doc, "term%06d ", i)
	}
	n := &graph.Node{ID: "large", Name: "Large", Type: graph.NodeFunction, FilePath: "a.go", DocComment: doc.String()}
	data, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(txn *badger.Txn) error { return txn.Set(nodeKey("main", n.ID), data) }); err != nil {
		t.Fatal(err)
	}
	// Freeze the reported failure mode: one node already exceeds a transaction.
	err = db.Update(func(txn *badger.Txn) error { return updateSearchNode(txn, "main", &graph.Node{}, n) })
	if !errors.Is(err, badger.ErrTxnTooBig) {
		t.Fatalf("fixture must exceed old per-node transaction: %v", err)
	}
	contribution := sharedKey("sn", "main", n.ID, n.FilePath)
	if err := db.Update(func(txn *badger.Txn) error { return txn.Set(contribution, data) }); err != nil {
		t.Fatal(err)
	}
	if err := backfillSearch(db); err != nil {
		t.Fatal(err)
	}
	if err := db.View(func(txn *badger.Txn) error {
		if _, err := txn.Get([]byte(searchSchemaKey)); err != nil {
			return err
		}
		for _, term := range []string{"term000000", "term002500", "term004999"} {
			key := append(fileIndexKey(lookupPrefix, "main", "where-word", term, n.ID), []byte(n.FilePath+"\x00")...)
			if _, err := txn.Get(key); err != nil {
				return fmt.Errorf("shared contributor %s: %w", term, err)
			}
			blocks, err := searchBlocks(txn, "main", []layers.SearchProbe{{Kind: "where-word", Value: term}})
			if err != nil {
				return err
			}
			count := 0
			for _, block := range blocks {
				count += block.count()
			}
			if count != 1 {
				t.Fatalf("%s: %d", term, count)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundSearchUpgradeKeepsReadsAvailable(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddNode(ctx, &graph.Node{ID: "a", Name: "Alpha", Type: graph.NodeFunction, FilePath: "a.go"}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(func(txn *badger.Txn) error { return txn.Delete([]byte(searchSchemaKey)) }); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	if err := s.startSearchUpgradeWithHooks(&searchBackfillHooks{Visit: func([]byte) { once.Do(func() { close(entered); <-release }) }}); err != nil {
		t.Fatal(err)
	}
	<-entered
	// These reads must finish while the builder is deliberately blocked.
	ready, err := s.SearchIndexReady(ctx)
	if err != nil || ready {
		close(release)
		t.Fatalf("ready=%t err=%v", ready, err)
	}
	ns, err := s.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil || len(ns) != 1 {
		close(release)
		t.Fatalf("legacy read %v %v", ns, err)
	}
	_, _, err = s.WhereCandidates(ctx, []layers.SearchProbe{{Kind: "where-name", Value: "Alpha"}})
	if !errors.Is(err, ErrSearchIndexUnavailable) {
		close(release)
		t.Fatalf("partial index exposed: %v", err)
	}
	// Worker startup subscribes before serving requests; that must not wait
	// for this background build either.
	subscribed := make(chan func(), 1)
	go func() { subscribed <- s.OnCommitted(func(NodeChange) {}) }()
	select {
	case unsubscribe := <-subscribed:
		defer unsubscribe()
	case <-time.After(time.Second):
		close(release)
		t.Fatal("worker subscription blocked on background search upgrade")
	}
	written := make(chan error, 1)
	go func() {
		written <- s.AddNode(ctx, &graph.Node{ID: "b", Name: "Beta", Type: graph.NodeFunction, FilePath: "b.go"})
	}()
	close(release)
	if err := s.WaitSearchUpgrade(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Alpha", "Beta"} {
		ns, _, err := s.WhereCandidates(ctx, []layers.SearchProbe{{Kind: "where-name", Value: name}})
		if err != nil || len(ns) != 1 {
			t.Fatalf("%s: %v %v", name, ns, err)
		}
	}
}

func TestBackgroundSearchUpgradeResumesAfterClose(t *testing.T) {
	path := t.TempDir()
	ctx := context.Background()
	s, err := NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddNode(ctx, &graph.Node{ID: "a", Name: "Alpha", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(func(txn *badger.Txn) error { return txn.Delete([]byte(searchSchemaKey)) }); err != nil {
		t.Fatal(err)
	}
	if err := s.startSearchUpgradeWithHooks(&searchBackfillHooks{Checkpoint: func(searchProgress) { s.searchUpgrade.cancel() }}); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitSearchUpgrade(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled build: %v", err)
	}
	if err := s.AddNode(ctx, &graph.Node{ID: "blocked", Type: graph.NodeFunction}); !errors.Is(err, context.Canceled) {
		t.Fatalf("mutation after failed upgrade: %v", err)
	}
	if err := s.ReplaceFile(ctx, "a.go", []*graph.Node{{ID: "a", Name: "Alpha", Type: graph.NodeFunction, FilePath: "a.go"}}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("replace file after failed upgrade: %v", err)
	}
	if err := s.ResumeMain(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("publication after failed upgrade: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.WaitSearchUpgrade(ctx); err != nil {
		t.Fatal(err)
	}
	ns, total, err := s.WhereCandidates(ctx, []layers.SearchProbe{{Kind: "where-name", Value: "Alpha"}})
	if err != nil || len(ns) != 1 || total != 1 {
		t.Fatalf("resumed result %v %d %v", ns, total, err)
	}
}

func TestSearchBitmapIndexMutations(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := context.Background()
	n := &graph.Node{ID: "n", Type: graph.NodeFunction, Name: "Serve", FilePath: "a.go", DocComment: "refreshing settings"}
	if err := s.AddNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	check := func(word string, want int) {
		t.Helper()
		ns, total, err := s.WhereCandidates(ctx, []layers.SearchProbe{{Kind: "where-word", Value: word}})
		if err != nil || len(ns) != want || total != 1 {
			t.Fatalf("%s: %v total=%d err=%v", word, ns, total, err)
		}
	}
	check("settings", 1)
	check("missing", 0)
	n.DocComment = "rebuilt index"
	if err := s.ReplaceFile(ctx, "a.go", []*graph.Node{n}, nil); err != nil {
		t.Fatal(err)
	}
	check("settings", 0)
	check("rebuilt", 1)
	visits := 0
	ctx = WithLookupObserver(ctx, func(string) { visits++ })
	check("missing", 0)
	if visits != 0 {
		t.Fatalf("missing lookup decoded %d nodes", visits)
	}
}

func TestReadOnlyOpenDoesNotUpgradeSearch(t *testing.T) {
	path := t.TempDir()
	s, err := NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddNode(context.Background(), &graph.Node{ID: "a", Name: "Alpha", Type: graph.NodeFunction, FilePath: "a.go"}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(func(txn *badger.Txn) error { return txn.Delete([]byte(searchSchemaKey)) }); err != nil {
		t.Fatal(err)
	}
	progress, err := json.Marshal(searchProgress{Phase: "nodes", Cursor: nodeKey("main", "a")})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(func(txn *badger.Txn) error { return txn.Set([]byte(searchProgressKey), progress) }); err != nil {
		t.Fatal(err)
	}
	want := databaseBytes(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewReadOnlyBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := databaseBytes(t, s)
	if !reflect.DeepEqual(got, want) {
		t.Fatal("read-only open changed database keys")
	}
	ns, err := s.QueryNodes(context.Background(), graph.NodeFilter{NamePattern: "Alpha"})
	if err != nil || len(ns) != 1 {
		t.Fatalf("legacy read: %v %v", ns, err)
	}
}

func TestSearchBackfillResumesCursor(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil).WithMemTableSize(1 << 20).WithValueThreshold(16 << 10))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for j := 0; j < 8; j++ {
		var doc strings.Builder
		for i := 0; i < 2000; i++ {
			fmt.Fprintf(&doc, "node%dword%06d ", j, i)
		}
		n := &graph.Node{ID: fmt.Sprint(j), Type: graph.NodeFunction, DocComment: doc.String()}
		data, _ := json.Marshal(n)
		if err := db.Update(func(txn *badger.Txn) error { return txn.Set(nodeKey("main", n.ID), data) }); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	var saved searchProgress
	err = backfillSearchContext(ctx, db, &searchBackfillHooks{Checkpoint: func(p searchProgress) {
		if p.Phase == "nodes" && len(p.Cursor) > 0 {
			saved = p
			cancel()
		}
	}})
	if !errors.Is(err, context.Canceled) || len(saved.Cursor) == 0 {
		t.Fatalf("interruption: %v %+v", err, saved)
	}
	visits := 0
	if err := backfillSearchContext(context.Background(), db, &searchBackfillHooks{Visit: func(key []byte) {
		visits++
		if bytes.Compare(key, saved.Cursor) <= 0 {
			t.Fatalf("revisited completed source %q <= %q", key, saved.Cursor)
		}
	}}); err != nil {
		t.Fatal(err)
	}
	if visits >= 8 {
		t.Fatalf("restarted whole backfill: %d", visits)
	}
	if err := db.View(func(txn *badger.Txn) error {
		for j := 0; j < 8; j++ {
			for _, word := range []int{0, 999, 1999} {
				term := fmt.Sprintf("node%dword%06d", j, word)
				blocks, err := searchBlocks(txn, "main", []layers.SearchProbe{{Kind: "where-word", Value: term}})
				if err != nil {
					return err
				}
				count := 0
				for _, block := range blocks {
					count += block.count()
				}
				if count != 1 {
					t.Fatalf("resumed membership %s: %d", term, count)
				}
			}
		}
		_, err := txn.Get([]byte(searchProgressKey))
		if !errors.Is(err, badger.ErrKeyNotFound) {
			t.Fatalf("cursor remains: %v", err)
		}
		_, err = txn.Get([]byte(searchSchemaKey))
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Compare every persisted key, including ordinals and ordering, after stopping
// at a block boundary, within a block, within a large node, or after flushing
// data but before recording the cursor. The small budget forces partial blocks.
func TestSearchBackfillCheckpointReplay(t *testing.T) {
	open := func(t *testing.T) *badger.DB {
		t.Helper()
		db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		wb := db.NewWriteBatch()
		defer wb.Cancel()
		for i := 0; i < searchBlockSize+3; i++ {
			n := graph.Node{ID: fmt.Sprintf("%06d", i), Name: "Common", Type: graph.NodeFunction}
			if i == 2 || i == 3 {
				var doc strings.Builder
				for j := 0; j < 200; j++ {
					fmt.Fprintf(&doc, "unique%06d ", j)
				}
				n.DocComment = doc.String()
			}
			data, _ := json.Marshal(n)
			if err := wb.Set(nodeKey("main", n.ID), data); err != nil {
				t.Fatal(err)
			}
		}
		if err := wb.Flush(); err != nil {
			t.Fatal(err)
		}
		return db
	}
	snapshot := func(db *badger.DB) map[string]string {
		out := map[string]string{}
		if err := db.View(func(txn *badger.Txn) error {
			it := txn.NewIterator(badger.DefaultIteratorOptions)
			defer it.Close()
			for it.Rewind(); it.Valid(); it.Next() {
				value, err := it.Item().ValueCopy(nil)
				if err != nil {
					return err
				}
				out[string(it.Item().Key())] = string(value)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	db := open(t)
	if err := backfillSearchContext(context.Background(), db, nil); err != nil {
		t.Fatal(err)
	}
	want := snapshot(db)
	for _, mode := range []string{"block", "within-block", "within-node", "before-cursor"} {
		t.Run(mode, func(t *testing.T) {
			db := open(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hooks := &searchBackfillHooks{}
			if mode != "block" {
				hooks.BufferBytes = 8 << 10
				hooks.Buffered = func(size int) {
					if size > hooks.BufferBytes {
						t.Fatalf("aggregation exceeded byte budget: %d > %d", size, hooks.BufferBytes)
					}
				}
			}
			cut := func(p searchProgress) {
				if p.Phase != "nodes" || len(p.Cursor) == 0 {
					return
				}
				if mode == "within-block" && !bytes.Equal(p.Cursor, nodeKey("main", "000002")) {
					return
				}
				cancel()
			}
			if mode == "before-cursor" {
				hooks.BeforeProgress = cut
			} else {
				hooks.Checkpoint = cut
			}
			if err := backfillSearchContext(ctx, db, hooks); !errors.Is(err, context.Canceled) {
				t.Fatalf("interruption: %v", err)
			}
			if err := backfillSearchContext(context.Background(), db, nil); err != nil {
				t.Fatal(err)
			}
			if got := snapshot(db); !reflect.DeepEqual(got, want) {
				t.Fatal("resumed database differs from uninterrupted upgrade")
			}
		})
	}
}

func TestSearchBackfillSnapshotBoundaries(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wb := db.NewWriteBatch()
	defer wb.Cancel()
	const count = searchBlockSize + 1
	for _, scope := range []string{"branch", "main"} {
		for i := 0; i < count; i++ {
			n := graph.Node{ID: fmt.Sprintf("%06d", i), Name: "Common", Type: graph.NodeFunction}
			data, err := json.Marshal(n)
			if err != nil {
				t.Fatal(err)
			}
			if err := wb.Set(nodeKey(scope, n.ID), data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := wb.Flush(); err != nil {
		t.Fatal(err)
	}
	visited := map[string]bool{}
	writes := map[string]int{}
	reads := 0
	if err := backfillSearchContext(context.Background(), db, &searchBackfillHooks{Visit: func(key []byte) {
		if visited[string(key)] {
			t.Fatalf("source visited twice: %q", key)
		}
		visited[string(key)] = true
	}, Container: func(key string, read bool) {
		writes[key]++
		if read {
			reads++
		}
	}}); err != nil {
		t.Fatal(err)
	}
	for key, count := range writes {
		if count != 1 {
			t.Fatalf("container %q written %d times in one block", key, count)
		}
	}
	if reads != 0 {
		t.Fatalf("fresh blocks performed %d merge reads", reads)
	}
	if len(visited) != 2*count {
		t.Fatalf("visited %d sources", len(visited))
	}
	if err := db.View(func(txn *badger.Txn) error {
		for _, scope := range []string{"branch", "main"} {
			blocks, err := searchBlocks(txn, scope, []layers.SearchProbe{{Kind: "where-word", Value: "common"}})
			if err != nil {
				return err
			}
			total := 0
			for _, block := range blocks {
				total += block.count()
			}
			if total != count {
				t.Fatalf("%s posting cardinality=%d", scope, total)
			}
			for i := 0; i < count; i++ {
				id := fmt.Sprintf("%06d", i)
				ordinal, err := searchNumber(txn, searchKey("id", scope, id))
				if err != nil {
					return err
				}
				item, err := txn.Get(searchKey("ordinal", scope, fmt.Sprintf("%016x", ordinal)))
				if err != nil {
					return err
				}
				if err := item.Value(func(value []byte) error {
					if string(value) != id {
						t.Fatalf("%s/%s ordinal %d maps to %q", scope, id, ordinal, value)
					}
					return nil
				}); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Run with -benchtime=1x. This measures only the additional search index on
// persisted legacy node rows, not the other graph indexes or fixture creation.
func BenchmarkSearchBackfillMillion(b *testing.B) {
	for iteration := 0; iteration < b.N; iteration++ {
		b.StopTimer()
		path := b.TempDir()
		db, err := badger.Open(graphWriterOptions(path).WithLogger(nil))
		if err != nil {
			b.Fatal(err)
		}
		wb := db.NewWriteBatch()
		wb.SetMaxPendingTxns(1)
		for i := 0; i < 1_000_000; i++ {
			n := graph.Node{
				ID: fmt.Sprintf("node%08d", i), Name: fmt.Sprintf("HandleRequest%d", i),
				QualifiedName: fmt.Sprintf("service%d.HandleRequest%d", i/1000, i),
				Type:          graph.NodeFunction, Package: fmt.Sprintf("service%d", i/1000),
				FilePath:   fmt.Sprintf("services/service%d/handler%d.go", i/1000, i/30),
				DocComment: "Handle a request, validate the configuration and return an error when authentication fails.",
				Signature:  "func(ctx context.Context, request *Request) (*Response, error)",
			}
			data, err := json.Marshal(n)
			if err != nil {
				b.Fatal(err)
			}
			if err := wb.Set(nodeKey("main", n.ID), data); err != nil {
				b.Fatal(err)
			}
		}
		if err := wb.Flush(); err != nil {
			b.Fatal(err)
		}
		if err := db.Close(); err != nil {
			b.Fatal(err)
		}
		diskBytes := func() int64 {
			var size int64
			if err := filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !entry.IsDir() {
					info, err := entry.Info()
					if err != nil {
						return err
					}
					size += info.Size()
				}
				return nil
			}); err != nil {
				b.Fatal(err)
			}
			return size
		}
		before := diskBytes()
		db, err = badger.Open(graphWriterOptions(path).WithLogger(nil))
		if err != nil {
			b.Fatal(err)
		}
		runtime.GC()
		stop, sampled := make(chan struct{}), make(chan uint64, 1)
		go func() {
			ticker := time.NewTicker(50 * time.Millisecond)
			defer ticker.Stop()
			var peak uint64
			for {
				var stats runtime.MemStats
				runtime.ReadMemStats(&stats)
				peak = max(peak, stats.HeapInuse)
				select {
				case <-stop:
					sampled <- peak
					return
				case <-ticker.C:
				}
			}
		}()
		b.StartTimer()
		err = backfillSearch(db)
		b.StopTimer()
		close(stop)
		peak := <-sampled
		if err != nil {
			db.Close()
			b.Fatal(err)
		}
		if err := db.Close(); err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(float64(peak), "peak-heap-B")
		b.ReportMetric(float64(before), "before-disk-B")
		b.ReportMetric(float64(diskBytes()-before), "added-disk-B")
	}
}
