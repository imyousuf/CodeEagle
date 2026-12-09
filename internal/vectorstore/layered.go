package vectorstore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/search"
	kit "github.com/imyousuf/CodeEagle/pkg/kit/vectorstore"
)

type segmentKey struct {
	scope             string
	generation, cache uint64
	fingerprint       [32]byte
}
type segmentValue struct {
	segment *kit.ExactSegment
	missing []string
	files   map[string]layers.File
	nodes   map[string]string
}

// SearchReport belongs to a request, never the shared vector handle.
type SearchReport struct {
	mu        sync.Mutex
	Missing   map[string]bool
	Exhausted bool
}
type searchReportKey struct{}

func WithSearchReport(ctx context.Context) (context.Context, *SearchReport) {
	r := &SearchReport{Missing: map[string]bool{}}
	return context.WithValue(ctx, searchReportKey{}, r), r
}
func (r *SearchReport) Counts() (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.Missing), r.Exhausted
}
func report(ctx context.Context, missing []string, exhausted bool) {
	if r, ok := ctx.Value(searchReportKey{}).(*SearchReport); ok {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, id := range missing {
			r.Missing[id] = true
		}
		r.Exhausted = r.Exhausted || exhausted
	}
}

func (vs *VectorStore) layerSegments(ctx context.Context, s *embedded.BranchStore) ([]*kit.ExactSegment, map[string]int, []string, error) {
	backend := s.LayerStorage()
	manifests := layers.NewStore(backend)
	owners := map[string]int{}
	var segments []*kit.ExactSegment
	var missing []string
	var values []segmentValue
	for _, scope := range s.ReadBranches() {
		m, err := manifests.Load(ctx, scope)
		if err != nil {
			return nil, nil, nil, err
		}
		if m.Generation == 0 {
			continue
		}
		// Manifest generation can restart after retirement, and a detached
		// reader can attach a reopened graph. Fingerprint actual file versions
		// so neither case can reuse a different manifest's path mask.
		encoded, err := json.Marshal(m)
		if err != nil {
			return nil, nil, nil, err
		}
		key := segmentKey{scope: scope, generation: m.Generation, cache: vs.CacheRevision() + 1, fingerprint: sha256.Sum256(encoded)}
		completeKey := key
		completeKey.cache = 0
		vs.segmentsMu.Lock()
		value, found := vs.segments[completeKey]
		if !found {
			value, found = vs.segments[key]
		}
		vs.segmentsMu.Unlock()
		if !found {
			index, err := layers.BuildIndex(ctx, backend.Cache(), m)
			if err != nil {
				return nil, nil, nil, err
			}
			nodes := index.Nodes()
			fileNodes := nodes[:0]
			paths := map[string]string{}
			for _, n := range nodes {
				if n.FilePath != "" {
					paths[n.ID] = n.FilePath
					fileNodes = append(fileNodes, n)
				}
			}
			segment, miss, err := vs.PrepareSegment(ctx, fileNodes)
			if err != nil {
				return nil, nil, nil, err
			}
			value = segmentValue{segment: segment, missing: miss, files: m.Files, nodes: paths}
			if len(miss) == 0 {
				key.cache = 0
			}
			vs.segmentsMu.Lock()
			for prior := range vs.segments {
				if prior.scope == scope {
					delete(vs.segments, prior)
				}
			}
			if vs.segments == nil || len(vs.segments) >= 128 {
				vs.segments = map[segmentKey]segmentValue{}
			}
			vs.segments[key] = value
			vs.segmentsMu.Unlock()
		}
		rank := len(segments)
		segments = append(segments, value.segment)
		for path := range value.files {
			if _, ok := owners[path]; !ok {
				owners[path] = rank
			}
		}
		for _, id := range value.missing {
			path := value.nodes[id]
			shadowed := false
			for parent, prior := range values {
				if p, exists := prior.nodes[id]; exists && owners[p] == parent {
					shadowed = true
					break
				}
			}
			if path != "" && owners[path] == rank && !shadowed {
				missing = append(missing, id)
			}
		}
		values = append(values, value)
	}
	return segments, owners, missing, nil
}

// SearchInView selects immutable layer segments using the caller's snapshot.
// The shared Store's graph pointer is never changed by a request.
func (vs *VectorStore) SearchInView(ctx context.Context, g graph.Store, q string, k int) ([]SearchResult, error) {
	s, ok := g.(*embedded.BranchStore)
	if !ok {
		return vs.Store.Search(ctx, q, k)
	}
	var out []SearchResult
	err := s.Snapshot(ctx, func(snapshot context.Context) error {
		active, err := s.HasLayers(snapshot)
		if err != nil {
			return err
		}
		if !active {
			out, err = vs.Store.Search(snapshot, q, k)
			return err
		}
		segments, owners, missing, err := vs.layerSegments(snapshot, s)
		if err != nil {
			return err
		}
		var stats kit.LayerSearchStats
		out, stats, err = vs.SearchLayered(snapshot, q, k, s, segments, owners)
		report(snapshot, missing, stats.Exhausted)
		return err
	})
	return out, err
}

// Search also covers consumers of the raw VectorSearcher API outside hybrid.
func (vs *VectorStore) Search(ctx context.Context, q string, k int) ([]SearchResult, error) {
	vs.validationMu.RLock()
	source := vs.graphSource
	vs.validationMu.RUnlock()
	return vs.SearchInView(ctx, source, q, k)
}
func (vs *VectorStore) UseGraph(g graph.Store) {
	vs.validationMu.Lock()
	defer vs.validationMu.Unlock()
	vs.Store.UseGraph(g)
	vs.graphSource = g
}

// FillViewCache snapshots only layer nodes, then releases the snapshot before
// calling the embedder. Every publication is content-addressed cache data.
func (vs *VectorStore) FillViewCache(ctx context.Context, s *embedded.BranchStore, limit int) ([]string, error) {
	var nodes []*graph.Node
	err := s.Snapshot(ctx, func(snapshot context.Context) error {
		backend := s.LayerStorage()
		store := layers.NewStore(backend)
		seen := map[string]bool{}
		for _, scope := range s.ReadBranches() {
			m, err := store.Load(snapshot, scope)
			if err != nil {
				return err
			}
			if m.Generation == 0 {
				continue
			}
			index, err := layers.BuildIndex(snapshot, backend.Cache(), m)
			if err != nil {
				return err
			}
			for _, n := range index.Nodes() {
				if seen[n.ID] {
					continue
				}
				visible, err := s.GetNode(snapshot, n.ID)
				if err == nil && visible.Properties[graph.PropGraphSource] == scope {
					nodes = append(nodes, visible)
					seen[n.ID] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return vs.FillLayerCache(ctx, nodes, limit)
}

// SearchView is the common seam for CLI, daemon and hybrid search. Providers
// without layer support retain conservative masking and version validation.
func SearchView(ctx context.Context, base search.VectorSearcher, g graph.Store, q string, k int) ([]search.Hit, error) {
	if v, ok := base.(interface {
		SearchInView(context.Context, graph.Store, string, int) ([]search.Hit, error)
	}); ok {
		return v.SearchInView(ctx, g, q, k)
	}
	hits, err := base.Search(ctx, q, k)
	if err != nil {
		return nil, err
	}
	out := make([]search.Hit, 0, len(hits))
	for _, h := range hits {
		if h.Node == nil {
			continue
		}
		n, e := g.GetNode(ctx, h.Node.ID)
		if e != nil {
			continue
		}
		if s, ok := g.(*embedded.BranchStore); ok {
			active, e := s.HasLayers(ctx)
			if e != nil {
				return nil, e
			}
			if active {
				if EmbeddableText(h.Node) != EmbeddableText(n) {
					continue
				}
				masked, e := s.LayerOwnsPath(ctx, n.FilePath)
				if e != nil {
					return nil, e
				}
				if masked {
					continue
				}
				validator, ok := base.(interface {
					VectorMatches(context.Context, *graph.Node) (bool, error)
				})
				if !ok {
					continue
				}
				current, e := validator.VectorMatches(ctx, n)
				if e != nil {
					return nil, e
				}
				if !current {
					continue
				}
			}
		}
		h.Node = n
		out = append(out, h)
	}
	return out, nil
}

// PendingInView reports actual cache misses, also for status/non-vector reads.
func (vs *VectorStore) PendingInView(ctx context.Context, s *embedded.BranchStore) (int, error) {
	ids, err := vs.PendingIDsInView(ctx, s)
	return len(ids), err
}
func (vs *VectorStore) PendingIDsInView(ctx context.Context, s *embedded.BranchStore) ([]string, error) {
	var missing []string
	err := s.Snapshot(ctx, func(snapshot context.Context) error {
		active, err := s.HasLayers(snapshot)
		if err != nil || !active {
			return err
		}
		_, _, missing, err = vs.layerSegments(snapshot, s)
		return err
	})
	return missing, err
}
