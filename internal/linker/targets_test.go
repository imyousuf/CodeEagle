package linker

import (
	"context"
	"fmt"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Model the indexed store contract, excluding database I/O from the benchmark.
// Embedding Store makes accidental unimplemented calls fail instead of silently
// turning the benchmark into a no-op.
type monorepoStore struct {
	graph.Store
	nodes        []*graph.Node
	files        map[string][]*graph.Node
	ids          map[string]*graph.Node
	names        map[string][]FileIndexEntry
	refs         map[string][]FileIndexEntry
	refNames     map[string][]FileIndexEntry
	strict       bool
	catalogReads atomic.Int64
	nameReads    atomic.Int64
	fileReads    atomic.Int64
	refReads     atomic.Int64
	moduleReads  atomic.Int64
}

func newMonorepoStore(f synthrepo.ScriptMonorepo) *monorepoStore {
	s := &monorepoStore{nodes: f.Nodes, files: map[string][]*graph.Node{}, ids: map[string]*graph.Node{}, names: map[string][]FileIndexEntry{}, refs: map[string][]FileIndexEntry{}, refNames: map[string][]FileIndexEntry{}}
	for _, n := range f.Nodes {
		s.files[n.FilePath] = append(s.files[n.FilePath], n)
		s.ids[n.ID] = n
		s.names[n.Name] = append(s.names[n.Name], FileIndexEntry{NodeID: n.ID, FilePath: n.FilePath, Name: n.Name})
	}
	for file, sites := range f.Sites {
		for _, site := range sites {
			kind := site.Kind
			if site.IsCall {
				kind = "call"
			}
			s.refs[file] = append(s.refs[file], FileIndexEntry{FilePath: file, NodeID: site.CallerID, Name: site.Name, Kind: kind, Qual: site.Qual, QualKind: site.QualKind, ImportPath: site.ImportPath, Line: site.Line, Col: site.Col})
		}
	}
	for _, refs := range s.refs {
		for _, ref := range refs {
			s.refNames[ref.Name] = append(s.refNames[ref.Name], ref)
		}
	}
	return s
}
func (s *monorepoStore) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ns := s.nodes
	if s.strict && f.FilePath == "" {
		return nil, fmt.Errorf("broad read-time query: %+v", f)
	}
	if f.FilePath != "" {
		ns = s.files[f.FilePath]
		s.fileReads.Add(1)
	}
	if f.Type == graph.NodeModule {
		s.moduleReads.Add(1)
	}
	var out []*graph.Node
	for _, n := range ns {
		if graph.Matches(n, f) {
			out = append(out, n)
		}
	}
	return out, nil
}
func (s *monorepoStore) GetNode(_ context.Context, id string) (*graph.Node, error) {
	if n := s.ids[id]; n != nil {
		return n, nil
	}
	return nil, fmt.Errorf("unknown node %s", id)
}
func (s *monorepoStore) SymbolsNamed(_ context.Context, name string) ([]FileIndexEntry, error) {
	s.nameReads.Add(1)
	return s.names[name], nil
}
func (s *monorepoStore) ReferencesTo(_ context.Context, name string) ([]FileIndexEntry, error) {
	s.catalogReads.Add(1)
	return s.refNames[name], nil
}

type preCatalogStore struct{ *monorepoStore }

func (s preCatalogStore) ReferencesTo(context.Context, string) ([]FileIndexEntry, error) {
	return nil, nil
}

func TestReadReferencesBeforeCatalogUpgrade(t *testing.T) {
	f := synthrepo.NewScriptMonorepo(2, 4, 4)
	s := newMonorepoStore(f)
	s.strict = true
	r := NewReferenceResolver(context.Background(), preCatalogStore{s})
	for _, tt := range []struct{ file, target string }{
		{"backend/s00/c0002.py", "backend/s00/lib/impl.py:Function"},
		{"web/p00/src/c0002.tsx", "web/p00/src/impl.ts:Function"},
	} {
		es, err := r.ResolveFile(tt.file)
		if err != nil || len(es) != 1 || es[0].TargetID != tt.target || es[0].Properties["confidence"] != "static" {
			t.Fatalf("%s edges=%+v err=%v", tt.file, es, err)
		}
	}
}

func TestReadReferences150FilesNeverScanTypes(t *testing.T) {
	f, files := synthrepo.ScriptCallersMonorepo()
	s := newMonorepoStore(f)
	s.strict = true
	r := NewReferenceResolver(context.Background(), s)
	started := time.Now()
	for _, file := range files {
		s.refs[file] = append(s.refs[file], FileIndexEntry{Name: "unrelated", FilePath: file, Kind: "call", QualKind: "bare", NodeID: file + ":Function"})
		es, err := r.ResolveNamedFile(file, map[string]bool{"get_db_session": true})
		if err != nil || len(es) != 1 || es[0].TargetID != "backend/s00/lib/impl.py:Function" || es[0].Properties["confidence"] != "static" {
			t.Fatalf("%s edges=%+v err=%v", file, es, err)
		}
	}
	if got := s.catalogReads.Load(); got != 3 {
		t.Fatalf("catalog reads=%d want3", got)
	}
	if got := s.nameReads.Load(); got != 1 {
		t.Fatalf("symbol-name reads=%d want1", got)
	}
	if got := s.fileReads.Load(); got > int64(len(files)+200) {
		t.Fatalf("file reads=%d want<=%d", got, len(files)+200)
	}
	// P2's lazy branch layer calls ResolveFiles on a filtered store. That
	// entry point must obey the same no-type-scan invariant as CLI fallback.
	materializer, err := NewResolver(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := materializer.ResolveFiles(context.Background(), files); err != nil {
		t.Fatal(err)
	}
	t.Logf("150 referring files in 30k-file repo: %s", time.Since(started))
}
func (s *monorepoStore) FileReferences(_ context.Context, file string) ([]FileIndexEntry, error) {
	s.refReads.Add(1)
	return s.refs[file], nil
}

func TestScriptMonorepoResolution(t *testing.T) {
	f := synthrepo.NewScriptMonorepo(50, 400, 200)
	s := newMonorepoStore(f)
	r, err := NewResolver(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	edges, err := r.ResolveFiles(context.Background(), f.Paths)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, e := range edges {
		if e.Type == graph.EdgeCalls {
			calls++
			source, target := s.ids[e.SourceID], s.ids[e.TargetID]
			if source == nil || target == nil || !strings.HasPrefix(target.FilePath, path.Dir(source.FilePath)+"/") || e.Properties["confidence"] != "static" {
				t.Fatalf("wrong service or confidence: %+v", e)
			}
		}
	}
	if calls != f.Calls {
		t.Fatalf("resolved %d calls, want %d", calls, f.Calls)
	}
	// These bounds catch repeated repository/file reads without flaky timing
	// assertions. The full workload is also measured by the benchmark below.
	if got := s.fileReads.Load(); got != int64(len(f.Paths)) {
		t.Fatalf("file reads=%d want=%d", got, len(f.Paths))
	}
	if got := s.refReads.Load(); got != int64(len(f.Paths)) {
		t.Fatalf("reference reads=%d want=%d", got, len(f.Paths))
	}
	if got := s.moduleReads.Load(); got != 1 {
		t.Fatalf("module index builds=%d want=1", got)
	}
	if r.scripts != nil {
		t.Fatal("resolution caches escaped the pass")
	}
	t.Logf("%d owners, %d resolved calls in %s", len(f.Paths), calls, time.Since(start))
}

func TestScriptResolutionPassIsolation(t *testing.T) {
	f := synthrepo.NewScriptMonorepo(2, 4, 4)
	s := newMonorepoStore(f)
	r, err := NewResolver(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	// The same resolver may be used by concurrent readers. Each pass owns its
	// module, directory, binding and target caches.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			es, err := r.ResolveFiles(context.Background(), f.Paths)
			if err != nil {
				t.Error(err)
				return
			}
			found := false
			for _, e := range es {
				if e.SourceID == "web/p00/src/c0002.tsx:Function" && e.TargetID == "web/p00/src/impl.ts:Function" {
					found = true
				}
			}
			if !found {
				t.Error("missing first-pass TS call")
			}
		}()
	}
	wg.Wait()
	// Simulate a new snapshot's tsconfig. Neither a successful nearest-config
	// lookup nor a barrel target from the previous pass may survive it.
	s.ids["web/p00/tsconfig.json"].Properties["paths"] = `{"@/*":["../p01/src/*"]}`
	es, err := r.ResolveFiles(context.Background(), []string{"web/p00/src/c0002.tsx"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range es {
		if e.SourceID == "web/p00/src/c0002.tsx:Function" && e.TargetID == "web/p01/src/impl.ts:Function" {
			found = true
		}
	}
	if !found {
		t.Fatal("stale config/barrel cache reused across passes")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.ResolveFiles(ctx, f.Paths); err != context.Canceled {
		t.Fatalf("canceled pass returned %v", err)
	}
	if r.scripts != nil {
		t.Fatal("resolution caches escaped the pass")
	}
}

func BenchmarkScriptMonorepo(b *testing.B) {
	f := synthrepo.NewScriptMonorepo(50, 400, 200)
	s := newMonorepoStore(f)
	for _, phase := range []string{"loadTargets", "ResolveFiles"} {
		b.Run(phase, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r, err := NewResolver(context.Background(), s)
				if err != nil {
					b.Fatal(err)
				}
				if phase == "loadTargets" {
					ns, err := r.loadTargets(context.Background(), f.Paths)
					if err != nil || len(ns) != len(f.Nodes) {
						b.Fatalf("nodes=%d want=%d err=%v", len(ns), len(f.Nodes), err)
					}
				} else {
					es, err := r.ResolveFiles(context.Background(), f.Paths)
					if err != nil {
						b.Fatal(err)
					}
					calls := 0
					for _, e := range es {
						if e.Type == graph.EdgeCalls {
							calls++
						}
					}
					if calls != f.Calls {
						b.Fatalf("calls=%d want=%d", calls, f.Calls)
					}
				}
			}
		})
	}
}
