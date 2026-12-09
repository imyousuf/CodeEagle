package vectorstore

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitvectorstore "github.com/imyousuf/CodeEagle/pkg/kit/vectorstore"
	"hash/fnv"
	"strconv"
	"sync"
)

// VectorStore retains the kit API while exposing validation at a caller's
// snapshot/view join. The kit's storage format and unlayered search stay intact.
type VectorStore struct {
	*kitvectorstore.Store
	validationMu   sync.RWMutex
	persistence    *BadgerPersistence
	detachedHashes map[string]string
	segmentsMu     sync.Mutex
	segments       map[segmentKey]segmentValue
	graphSource    graph.Store
}

func (vs *VectorStore) Available() bool { return vs != nil && vs.Store.Available() }

// VectorMatches compares the persisted version of the embedded text with the
// visible node, rather than comparing two freshly hydrated graph nodes. Missing
// hashes are deliberately ineligible until the node has been embedded again.
func (vs *VectorStore) VectorMatches(ctx context.Context, n *graph.Node) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if vs == nil || n == nil {
		return false, nil
	}
	vs.validationMu.RLock()
	defer vs.validationMu.RUnlock()
	var recorded string
	if vs.persistence == nil {
		recorded = vs.detachedHashes[n.ID]
	} else {
		var err error
		recorded, err = vs.persistence.TextHash(n.ID)
		if err != nil {
			return false, err
		}
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(EmbeddableText(n)))
	return recorded != "" && recorded == strconv.FormatUint(h.Sum64(), 16), nil
}

// Retain the version map of this detached index, not a future writer's hashes.
func (vs *VectorStore) Detach() error {
	vs.validationMu.Lock()
	defer vs.validationMu.Unlock()
	if vs.persistence == nil {
		return nil
	}
	if graph, ok := vs.graphSource.(*embedded.BranchStore); ok {
		if err := graph.Snapshot(context.Background(), func(ctx context.Context) error { _, _, _, err := vs.layerSegments(ctx, graph); return err }); err != nil {
			return err
		}
	}
	hashes, err := vs.persistence.TextHashes()
	if err != nil {
		return err
	}
	if err := vs.Store.Detach(); err != nil {
		return err
	}
	vs.detachedHashes = hashes
	vs.persistence = nil
	return nil
}
func (vs *VectorStore) Close() error {
	vs.validationMu.Lock()
	defer vs.validationMu.Unlock()
	err := vs.Store.Close()
	vs.persistence = nil
	vs.detachedHashes = nil
	return err
}
