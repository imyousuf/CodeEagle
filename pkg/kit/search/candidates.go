package search

import (
	"context"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Candidates contains the same intermediate results as KeywordSearch's name
// and exact-package queries. Scanned counts predicate visits, before type
// filtering. Providers must preserve the store's scope and snapshot semantics.
type Candidates struct {
	Names    []*graph.Node
	Packages [][]*graph.Node
	Scanned  int
}

type CandidateProvider interface {
	KeywordCandidates(context.Context, []string) (*Candidates, error)
}

type candidateKey struct{}
type CandidateFunc func(context.Context, graph.Store, []string) (*Candidates, error)

// WithCandidates installs a snapshot-aware accelerator. A nil result requests
// the ordinary scan, including when the accelerator cannot serve that snapshot.
func WithCandidates(ctx context.Context, fn CandidateFunc) context.Context {
	return context.WithValue(ctx, candidateKey{}, fn)
}

func candidates(ctx context.Context, store graph.Store, terms []string) (*Candidates, error) {
	if fn, ok := ctx.Value(candidateKey{}).(CandidateFunc); ok {
		return fn(ctx, store, terms)
	}
	if p, ok := store.(CandidateProvider); ok {
		return p.KeywordCandidates(ctx, terms)
	}
	return nil, nil
}

// ScanCandidates is also used by remote adapters so NameMatch runs inside the
// server's snapshot, rather than filtering already-shadowed nodes on the client.
func ScanCandidates(ctx context.Context, store graph.Store, terms []string) (*Candidates, error) {
	c := &Candidates{Packages: make([][]*graph.Node, len(terms))}
	var err error
	c.Names, err = store.QueryNodes(ctx, graph.NodeFilter{NameMatch: func(name string) bool {
		c.Scanned++
		tokens := Tokenize(name)
		for _, term := range terms {
			if TermCredit(term, tokens) > 0 {
				return true
			}
		}
		return false
	}})
	if err != nil {
		return nil, err
	}
	for i, term := range terms {
		c.Packages[i], _ = store.QueryNodes(ctx, graph.NodeFilter{Package: term})
	}
	return c, nil
}

// KeywordCandidates selects an installed accelerator, falling back to a scan.
func KeywordCandidates(ctx context.Context, store graph.Store, terms []string) (*Candidates, error) {
	c, err := candidates(ctx, store, terms)
	if err == nil && c != nil {
		return c, nil
	}
	return ScanCandidates(ctx, store, terms)
}
