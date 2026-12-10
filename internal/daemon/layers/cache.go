// Package layers supplies generation-keyed layer indexes for daemon views.
package layers

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	model "github.com/imyousuf/CodeEagle/internal/layers"
)

// Cache is shared by requests of one database. Metadata and manifests must be
// read inside the caller's graph Snapshot. Old snapshots can rebuild old
// generations without replacing a newer cached index. Eviction affects only
// performance; returned immutable indexes remain valid.
type Cache struct {
	mu       sync.Mutex
	store    *model.Store
	parsed   *parsecache.Cache
	indexes  map[string]*model.Index
	building map[model.Metadata]*indexBuild
	limit    int
}

type indexBuild struct {
	done  chan struct{}
	index *model.Index
	err   error
}

func New(store *model.Store, parsed *parsecache.Cache, limit int) *Cache {
	if limit <= 0 {
		limit = 512
	}
	return &Cache{store: store, parsed: parsed, indexes: map[string]*model.Index{}, limit: limit}
}
func (c *Cache) Get(ctx context.Context, scope string) (*model.Index, error) {
	meta, err := c.store.Metadata(ctx, scope)
	if err != nil {
		return nil, err
	}
	if meta.Generation == 0 {
		return nil, nil
	}
	c.mu.Lock()
	index := c.indexes[scope]
	if index != nil && index.Metadata() == meta {
		c.mu.Unlock()
		return index, nil
	}
	if pending := c.building[meta]; pending != nil {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-pending.done:
			return pending.index, pending.err
		}
	}
	if c.building == nil {
		c.building = map[model.Metadata]*indexBuild{}
	}
	pending := &indexBuild{done: make(chan struct{})}
	c.building[meta] = pending
	c.mu.Unlock()
	pending.index, pending.err = c.build(ctx, scope)
	c.mu.Lock()
	delete(c.building, meta)
	close(pending.done)
	c.mu.Unlock()
	return pending.index, pending.err
}

func (c *Cache) build(ctx context.Context, scope string) (*model.Index, error) {
	timingsOn := os.Getenv("CODEEAGLE_TIMINGS") == "1"
	started := time.Now()
	m, err := c.store.Load(ctx, scope)
	if err != nil {
		return nil, err
	}
	loadDur := time.Since(started)
	buildStart := time.Now()
	index, err := model.BuildIndex(ctx, c.parsed, m)
	if err != nil {
		return nil, err
	}
	if timingsOn {
		fmt.Fprintf(os.Stderr, "layer view_index scope=%s files=%d load=%dms build=%dms total=%dms\n",
			scope, len(m.Files), loadDur.Milliseconds(), time.Since(buildStart).Milliseconds(), time.Since(started).Milliseconds())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.indexes[scope]
	if current == nil || current.Metadata().Generation <= index.Metadata().Generation {
		if current == nil && len(c.indexes) >= c.limit {
			for key := range c.indexes {
				delete(c.indexes, key)
				break
			}
		}
		c.indexes[scope] = index
	}
	return index, nil
}

type Stack struct {
	layers []*model.Index
	main   string
}

// Stack orders dirty then committed, omitting committed when it is main.
// main is the materialized graph scope, not an eagerly copied graph index.
func (c *Cache) Stack(ctx context.Context, dirty, committed, main string) (*Stack, error) {
	s := &Stack{main: main}
	seen := map[string]bool{main: true}
	for _, scope := range []string{dirty, committed} {
		if scope == "" || seen[scope] {
			continue
		}
		seen[scope] = true
		i, err := c.Get(ctx, scope)
		if err != nil {
			return nil, err
		}
		if i != nil {
			s.layers = append(s.layers, i)
		}
	}
	return s, nil
}
func (s *Stack) Layers() []*model.Index { return append([]*model.Index(nil), s.layers...) }
func (s *Stack) Main() string           { return s.main }

// File returns the highest layer entry, including tombstones. false means
// the path belongs to main. Consumers implement masking before filtering.
func (s *Stack) File(path string) (model.File, *model.Index, bool) {
	for _, i := range s.layers {
		if f, ok := i.File(path); ok {
			return f, i, true
		}
	}
	return model.File{}, nil, false
}
