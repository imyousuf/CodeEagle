// Package postings accelerates keyword candidate selection. It retains only the
// latest publication of each scope. Older snapshots and commit/delivery races
// use persistent lookups; they never combine postings from another generation.
package postings

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	search "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

// entry deliberately excludes doc comments, properties, metrics and source text.
// Clone retained strings so parser-owned buffers cannot stay resident.
type entry struct{ name, pkg string }

type scope struct {
	generation uint64
	nodes      map[string]entry
	words      map[string]map[string]bool
	packages   map[string]map[string]bool
	vocabulary []string
	valid      bool
}

func newScope() *scope {
	return &scope{nodes: map[string]entry{}, words: map[string]map[string]bool{}, packages: map[string]map[string]bool{}, valid: true}
}
func changeSet(m map[string]map[string]bool, word, id string, add bool) {
	if add {
		if m[word] == nil {
			m[word] = map[string]bool{}
		}
		m[word][id] = true
	} else if ids := m[word]; ids != nil {
		delete(ids, id)
		if len(ids) == 0 {
			delete(m, word)
		}
	}
}
func (s *scope) remove(id string) {
	if n, ok := s.nodes[id]; ok {
		for _, word := range search.Tokenize(n.name) {
			changeSet(s.words, word, id, false)
		}
		changeSet(s.packages, n.pkg, id, false)
		delete(s.nodes, id)
	}
}
func (s *scope) put(n *graph.Node) {
	s.remove(n.ID)
	id, name, pkg := strings.Clone(n.ID), strings.Clone(n.Name), strings.Clone(n.Package)
	s.nodes[id] = entry{name, pkg}
	for _, word := range search.Tokenize(name) {
		changeSet(s.words, strings.Clone(word), id, true)
	}
	changeSet(s.packages, pkg, id, true)
}
func (s *scope) sortWords() {
	s.vocabulary = make([]string, 0, len(s.words))
	for word := range s.words {
		s.vocabulary = append(s.vocabulary, word)
	}
	sort.Strings(s.vocabulary)
}

type Index struct {
	mu     sync.RWMutex
	scopes map[string]*scope
	stop   func()
}

// New subscribes before the initial snapshot. Events already included in that
// snapshot are ignored, and events after it are applied in commit order.
func New(ctx context.Context, store *embedded.BranchStore) (*Index, error) {
	i := &Index{scopes: map[string]*scope{}}
	i.stop = store.OnCommitted(i.apply)
	i.mu.Lock()
	err := store.Snapshot(ctx, func(ctx context.Context) error {
		generations, err := store.ScopeGenerations(ctx)
		if err != nil {
			return err
		}
		for _, name := range store.ReadBranches() {
			if _, ok := i.scopes[name]; ok {
				continue
			}
			nodes, err := store.View(name, []string{name}).QueryNodes(ctx, graph.NodeFilter{})
			if err != nil {
				return err
			}
			s := newScope()
			s.generation = generations[name]
			for _, n := range nodes {
				s.put(n)
			}
			s.sortWords()
			i.scopes[name] = s
		}
		return nil
	})
	i.mu.Unlock()
	if err != nil {
		i.stop()
		return nil, err
	}
	return i, nil
}
func (i *Index) Close() { i.stop() }
func (i *Index) apply(c embedded.NodeChange) {
	i.mu.Lock()
	defer i.mu.Unlock()
	s := i.scopes[c.Scope]
	if s == nil {
		// Generation one is necessarily a new, empty scope. A previously
		// materialised scope that was not loaded must use persistent lookups.
		s = newScope()
		s.valid = c.Generation == 1
		i.scopes[c.Scope] = s
	}
	if c.Generation < s.generation {
		return
	}
	if c.Reset {
		fresh := newScope()
		fresh.generation = c.Generation
		fresh.valid = false
		i.scopes[c.Scope] = fresh
		return
	}
	if c.Generation == s.generation {
		return
	}
	if c.Generation != s.generation+1 {
		s.valid = false
	}
	for _, id := range c.Deleted {
		s.remove(id)
	}
	for _, n := range c.Upserts {
		s.put(n)
	}
	s.generation = c.Generation
	if len(c.Upserts) > 0 || len(c.Deleted) > 0 {
		s.vocabulary = nil
	}
}

func appendNodes(ctx context.Context, dst []*graph.Node, ids map[string]bool, store *embedded.BranchStore, seen map[string]bool) ([]*graph.Node, error) {
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	for _, id := range ordered {
		if !seen[id] {
			seen[id] = true
			n, err := store.GetNode(ctx, id)
			if err != nil {
				return nil, err
			}
			dst = append(dst, n)
		}
	}
	return dst, nil
}

// Candidates uses cached postings only when every read scope matches the
// snapshot and its sorted vocabulary is ready. Other snapshots use persistent
// lookups, without rebuilding or sorting a main-sized index in the request.
func (i *Index) Candidates(ctx context.Context, store graph.Store, terms []string) (*search.Candidates, error) {
	s, ok := store.(*embedded.BranchStore)
	if !ok {
		return nil, nil
	}
	// Physical postings do not encode path masks or parser-cache versions.
	// Use persistent and layer indexes in the request's masked snapshot.
	layered, err := s.HasLayers(ctx)
	if err != nil {
		return nil, err
	}
	if layered {
		return s.KeywordCandidates(ctx, terms)
	}
	gens, err := s.ScopeGenerations(ctx)
	if err != nil {
		return nil, err
	}
	// Writes can invalidate the vocabulary without invalidating node postings.
	// Re-sorting it here would make the first query after a write main-sized.
	i.mu.RLock()
	for name, gen := range gens {
		if p := i.scopes[name]; p == nil || !p.valid || p.generation != gen || p.vocabulary == nil {
			i.mu.RUnlock()
			return s.KeywordCandidates(ctx, terms)
		}
	}
	defer i.mu.RUnlock()
	c := &search.Candidates{Packages: make([][]*graph.Node, len(terms))}
	seen := map[string]bool{}
	pkgSeen := make([]map[string]bool, len(terms))
	for j := range pkgSeen {
		pkgSeen[j] = map[string]bool{}
	}
	for _, name := range s.ReadBranches() {
		p := i.scopes[name]
		c.Scanned += len(p.nodes)
		for id := range seen {
			if _, ok := p.nodes[id]; ok {
				c.Scanned--
			}
		}
		ids := map[string]bool{}
		for j, term := range terms {
			for id := range p.words[term] {
				ids[id] = true
			}
			if len(term) >= 4 {
				for k := sort.SearchStrings(p.vocabulary, term); k < len(p.vocabulary) && strings.HasPrefix(p.vocabulary[k], term); k++ {
					for id := range p.words[p.vocabulary[k]] {
						ids[id] = true
					}
				}
			}
			c.Packages[j], err = appendNodes(ctx, c.Packages[j], p.packages[term], s.View(name, []string{name}), pkgSeen[j])
			if err != nil {
				return nil, err
			}
		}
		c.Names, err = appendNodes(ctx, c.Names, ids, s.View(name, []string{name}), seen)
		if err != nil {
			return nil, err
		}
	}
	return c, nil
}
