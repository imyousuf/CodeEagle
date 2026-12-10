package embedded

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	search "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

func TestIndexedCandidateParity(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, n := range []*graph.Node{{ID: "a", Name: "AlphaBeta", Type: graph.NodeFunction, FilePath: "a.go", Package: "alpha"}, {ID: "b", Name: "Other", Type: graph.NodeFunction, FilePath: "b.go"}, {ID: "c", Name: "Gamma", Type: graph.NodeFunction, FilePath: "c.go"}} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	other := s.View("other", []string{"other"})
	if err := other.AddNode(ctx, &graph.Node{ID: "a", Name: "Override", Type: graph.NodeFunction, FilePath: "a.go"}); err != nil {
		t.Fatal(err)
	}
	f := layers.File{Blob: "blob", ParserVersion: "test", ConfigHash: "cfg"}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"b.go": f, "c.go": {Deleted: true}}}
	if err := s.LayerStorage().Cache().Put(ctx, layers.CacheKey(m.Metadata, "b.go", f), &parsecache.Entry{FilePath: "b.go", Nodes: []*graph.Node{{ID: "b-new", Name: "AlphaNew", Type: graph.NodeFunction, FilePath: "b.go"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := layers.NewStore(s.LayerStorage()).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	for _, reads := range [][]string{{"main"}, {"other", "main"}, {"feature", "main"}, {"feature", "other", "main"}} {
		view := s.View(reads[0], reads)
		for _, terms := range [][]string{{"alpha"}, {"alph"}, {"override"}, {"other"}, {"missing"}, {"gamma", "alpha"}, {"alpha", "override"}, {"override", "alpha"}} {
			if err := view.Snapshot(ctx, func(ctx context.Context) error {
				got, err := view.KeywordCandidates(ctx, terms)
				if err != nil {
					return err
				}
				want, err := search.ScanCandidates(ctx, view, terms)
				if err != nil {
					return err
				}
				ids := func(ns []*graph.Node) []string {
					out := []string{}
					for _, n := range ns {
						out = append(out, n.ID)
					}
					sort.Strings(out)
					return out
				}
				if got.Scanned != want.Scanned || !reflect.DeepEqual(ids(got.Names), ids(want.Names)) {
					t.Errorf("%v %v: got count %d names %v want count %d names %v", reads, terms, got.Scanned, ids(got.Names), want.Scanned, ids(want.Names))
				}
				a := search.KeywordSearch(ctx, view, strings.Join(terms, " "), nil)
				b := search.KeywordSearch(search.WithCandidates(ctx, search.ScanCandidates), view, strings.Join(terms, " "), nil)
				aj, _ := json.Marshal(a)
				bj, _ := json.Marshal(b)
				if string(aj) != string(bj) {
					t.Errorf("keyword scoring changed: %v %v\ngot %s\nwant %s", reads, terms, aj, bj)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}
