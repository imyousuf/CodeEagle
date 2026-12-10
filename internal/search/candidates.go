package search

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

func indexedCandidates(ctx context.Context, s graph.Store, terms []string) (*kitsearch.Candidates, error) {
	if indexed, ok := s.(kitsearch.CandidateProvider); ok {
		return indexed.KeywordCandidates(ctx, terms)
	}
	return kitsearch.ScanCandidates(ctx, s, terms)
}
