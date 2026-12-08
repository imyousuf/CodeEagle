package embedded_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Exposing only graph.Store deliberately hides the optional capability.
type fallbackStore struct {
	graph.Store
	deletes, adds int
}

func (s *fallbackStore) DeleteByFile(ctx context.Context, path string) error {
	s.deletes++
	return s.Store.DeleteByFile(ctx, path)
}
func (s *fallbackStore) AddNode(ctx context.Context, n *graph.Node) error {
	s.adds++
	return s.Store.AddNode(ctx, n)
}

type replacingStore struct {
	*fallbackStore
	base  *embedded.BranchStore
	calls int
	stamp time.Time
	fail  error
}

func (s *replacingStore) ReplaceFile(ctx context.Context, path string, ns []*graph.Node, es []*graph.Edge) error {
	s.calls++
	for _, n := range ns {
		if !n.UpdatedAt.Equal(s.stamp) {
			return errors.New("timestamp not set before replacement")
		}
	}
	if s.fail != nil {
		return s.fail
	}
	return s.base.ReplaceFile(ctx, path, ns, es)
}

func TestIndexerUsesOptionalFileReplacement(t *testing.T) {
	for _, mode := range []string{"replace", "fallback", "failure"} {
		t.Run(mode, func(t *testing.T) {
			base, err := embedded.NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { base.Close() })
			fallback := &fallbackStore{Store: base}
			stamp := time.Unix(1700000000, 0)
			wrapped := &replacingStore{fallbackStore: fallback, base: base, stamp: stamp}
			var store graph.Store = wrapped
			if mode == "fallback" {
				store = fallback
			}
			sentinel := errors.New("replacement failed")
			if mode == "failure" {
				wrapped.fail = sentinel
			}
			registry := parser.NewRegistry()
			registry.Register(golang.NewParser())
			root := t.TempDir()
			idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: store, ParserRegistry: registry, RepoRoots: []string{root}, Logger: func(string, ...any) {}})
			ctx := context.Background()
			err = idx.IndexFileWithContent(ctx, filepath.Join(root, "a.go"), []byte("package a\nfunc First() {}\n"), "hash1", stamp)
			if mode == "failure" {
				if !errors.Is(err, sentinel) {
					t.Fatalf("error=%v want wrapped replacement failure", err)
				}
				if idx.HasChanges() || idx.Stats().FilesIndexed != 0 {
					t.Error("failed file recorded as indexed")
				}
				if fallback.adds != 0 || fallback.deletes != 0 {
					t.Error("failure fell through to per-node writes")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := idx.IndexFileWithContent(ctx, filepath.Join(root, "a.go"), []byte("package a\nfunc Second() {}\n"), "hash2", stamp); err != nil {
				t.Fatal(err)
			}
			if mode == "replace" && (wrapped.calls != 2 || fallback.deletes != 0) {
				t.Fatalf("replace calls=%d fallback deletes=%d", wrapped.calls, fallback.deletes)
			}
			if mode == "fallback" && (fallback.deletes != 2 || fallback.adds == 0) {
				t.Fatalf("fallback deletes=%d adds=%d", fallback.deletes, fallback.adds)
			}
			ns, err := base.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFunction})
			if err != nil {
				t.Fatal(err)
			}
			if len(ns) != 1 || ns[0].Name != "Second" || !ns[0].UpdatedAt.Equal(stamp) {
				t.Fatalf("replacement result: %+v", ns)
			}
		})
	}
}
