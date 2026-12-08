package search_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/search"
)

type candidateStore struct {
	*memstore.Store
	candidates *search.Candidates
	err        error
	scans      int
}

func (s *candidateStore) KeywordCandidates(context.Context, []string) (*search.Candidates, error) {
	return s.candidates, s.err
}
func (s *candidateStore) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	s.scans++
	return s.Store.QueryNodes(ctx, f)
}

func TestCandidateProviderPreservesScoresAndScanFallback(t *testing.T) {
	ctx := context.Background()
	s := &candidateStore{Store: memstore.New()}
	for _, n := range []*graph.Node{{ID: "a", Name: "HTTP Authentication", Type: graph.NodeFunction}, {ID: "b", Name: "Generic", Package: "auth", Type: graph.NodeFunction}, {ID: "c", Name: "Other", Type: graph.NodeFile}} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	want := search.KeywordSearch(ctx, s.Store, "auth http", nil)
	c, err := search.ScanCandidates(ctx, s.Store, search.QueryTerms("auth http"))
	if err != nil {
		t.Fatal(err)
	}
	s.candidates = c
	got := search.KeywordSearch(ctx, s, "auth http", nil)
	if s.scans != 0 || !reflect.DeepEqual(want, got) {
		t.Fatalf("candidate scores differ: scans %d %+v %+v", s.scans, want, got)
	}
	for _, providerErr := range []error{nil, errors.New("accelerator unavailable")} {
		s.candidates = nil
		s.err = providerErr
		s.scans = 0
		got = search.KeywordSearch(ctx, s, "auth http", nil)
		if s.scans == 0 || !reflect.DeepEqual(want, got) {
			t.Fatal("scan fallback differs")
		}
	}
}
