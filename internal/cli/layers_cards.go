package cli

import (
	"context"
	"encoding/json"
	"github.com/imyousuf/CodeEagle/internal/daemon/summaries"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"os"
	"path/filepath"
)

type cardBlobKey struct{}
type cardBlobReads struct {
	repositories map[string]string
	readers      map[string]*gitutil.BlobReader
}

// A card publication may probe several README spellings for many packages.
// Resolve each repository and start cat-file only once for that publication.
func cardBlobContext(ctx context.Context) (context.Context, func()) {
	if _, ok := ctx.Value(cardBlobKey{}).(*cardBlobReads); ok {
		return ctx, func() {}
	}
	cache := &cardBlobReads{repositories: map[string]string{}, readers: map[string]*gitutil.BlobReader{}}
	return context.WithValue(ctx, cardBlobKey{}, cache), func() {
		for _, r := range cache.readers {
			_ = r.Close()
		}
	}
}

func committedCardREADME(ctx context.Context, s packageStore, root, dir, name string) ([]byte, error) {
	if !indexer.IsGitRepo(root) {
		return os.ReadFile(filepath.Join(summaries.Directory(root, dir), name))
	}
	ctx, closeReads := cardBlobContext(ctx)
	defer closeReads()
	cache := ctx.Value(cardBlobKey{}).(*cardBlobReads)
	repoID := cache.repositories[root]
	if repoID == "" {
		id, err := gitutil.ResolveIdentity(root)
		if err != nil {
			return nil, err
		}
		repoID = id.RepositoryID
		cache.repositories[root] = repoID
	}
	owner, ok := s.(interface{ LayerStorage() *embedded.LayerStorage })
	if !ok {
		return nil, os.ErrNotExist
	}
	path := filepath.ToSlash(filepath.Join(dir, name))
	files, err := layers.NewStore(owner.LayerStorage()).MainFiles(ctx, repoID, []string{path})
	if err != nil {
		return nil, err
	}
	file := files[path]
	if file.Deleted || file.Blob == "" {
		return nil, os.ErrNotExist
	}
	reader := cache.readers[root]
	if reader == nil {
		reader, err = gitutil.NewBlobReader(ctx, root)
		if err != nil {
			return nil, err
		}
		cache.readers[root] = reader
	}
	return reader.Read(ctx, file.Blob)
}

// Only called when no main package card exists. Package-filtered reads use
// the layered index and main's package posting list, never a graph scan.
func layerPackageCard(ctx context.Context, s *embedded.BranchStore, path, pkg, language string) *graph.Node {
	if pkg == "" {
		return nil
	}
	ns, err := s.QueryNodes(ctx, graph.NodeFilter{Package: pkg, Language: language})
	if err != nil {
		return nil
	}
	var facts []*graph.Node
	for _, n := range ns {
		if filepath.Dir(n.FilePath) == filepath.Dir(path) {
			facts = append(facts, n)
		}
	}
	if len(facts) == 0 {
		return nil
	}
	card := indexer.BuildPackageCard(facts, "", nil)
	data, err := json.Marshal(card)
	if err != nil {
		return nil
	}
	return &graph.Node{Package: pkg, Properties: map[string]string{"package_card": string(data), "layer_card": "true"}}
}
