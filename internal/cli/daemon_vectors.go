package cli

import (
	"context"
	"os"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/embedding/ollama"
	"github.com/imyousuf/CodeEagle/pkg/kit/embedding/vertex"
)

func init() {
	// The vector handle embeds with whatever DetectProvider returns, and that
	// open is not in this file. Replacing the factories is the seam that puts
	// the query LRU on the daemon's provider before the first where or rag.
	if workerCommand() {
		vectorstore.EnableModelWarmup()
	}
	embedding.RegisterProvider(ollama.Name, vectorstore.NewCachingOllama)
	embedding.RegisterProvider(vertex.Name, vectorstore.NewCachingVertex)
}

// workerCommand reports whether this process is the long-running worker.
// That process opens the vector handle at start, which is when the model is
// warmed. A one-shot command embeds its own query and then exits.
func workerCommand() bool {
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			return arg == "worker"
		}
		name, _, hasValue := strings.Cut(arg, "=")
		if hasValue {
			continue
		}
		switch name {
		case "--config", "--db-path", "--branch", "--project-name", "-p":
			i++
		}
	}
	return false
}

func commandAgentVectors(ctx context.Context, cfg *config.Config, s *embedded.BranchStore, branch string) (*vectorstore.VectorStore, func()) {
	if o, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
		vectorstore.Warm(o.vectors)
		return o.vectors, func() {}
	}
	vs := openAgentVectorStore(cfg, s, branch)
	return vs, func() {
		if vs != nil {
			vs.Close()
		}
	}
}

func syncStore(ctx context.Context, cfg *config.Config, paths []string) (*embedded.BranchStore, string, error) {
	if ctx.Value(daemonOwnerKey{}) != nil {
		return ownerSyncStore(ctx, cfg, paths)
	}
	var lock *daemon.Lock
	if ctx.Value(directLeaseKey{}) == nil {
		var err error
		lock, err = daemon.WriteLock(ctx, cfg.ResolveDBPath(""))
		if err != nil {
			return nil, "", err
		}
	}
	s, b, err := embedded.OpenReadWrite(cfg, paths, "")
	if err != nil {
		if lock != nil {
			lock.Close()
		}
		return nil, "", err
	}
	if lock != nil {
		s.OnClose(lock.Close)
	}
	return s, b, nil
}

// verbVectors is the optional index for a code verb. Inside the daemon it is
// the handle opened at worker start, so query embeddings stay in the shared
// LRU. A one-shot where, with no daemon and an index on disk, opens that
// index read-only through the same caching providers. Nil means keywords
// only: no handle, an empty index, or an embedder that is not configured.
func verbVectors(ctx context.Context, cfg *config.Config, store *embedded.BranchStore, branch, op string) (search.VectorSearcher, func()) {
	if o, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok && o != nil {
		if o.vectors == nil || !o.vectors.Available() {
			return nil, func() {}
		}
		vectorstore.Warm(o.vectors)
		if store == nil {
			return o.vectors, func() {}
		}
		return ownerVectorView{VectorSearcher: o.vectors, graph: store}, func() {}
	}
	if op != "where" || cfg == nil || store == nil || !vectorIndexPresent(cfg) {
		return nil, func() {}
	}
	if branch == "" {
		branch = store.WriteBranch()
	}
	vs, err := openReadOnlyVectorStore(cfg, store, branch, nil)
	if err != nil || vs == nil {
		return nil, func() {}
	}
	loaded, err := vs.Load()
	if err != nil || !loaded || !vs.Available() {
		vs.Close()
		return nil, func() {}
	}
	return vs, func() { vs.Close() }
}

func vectorIndexPresent(cfg *config.Config) bool {
	if cfg == nil || cfg.ConfigDir == "" {
		return false
	}
	info, err := os.Stat(vectorIndexPath(cfg))
	return err == nil && !info.IsDir()
}

func commandVectors(ctx context.Context, cfg *config.Config, s *embedded.BranchStore, branch string, write bool, log func(string, ...any)) (*vectorstore.VectorStore, func(), error) {
	if o, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
		vectorstore.Warm(o.vectors)
		return o.vectors, func() {}, nil
	}
	var vs *vectorstore.VectorStore
	var err error
	if write {
		vs, err = openVectorStore(cfg, s, branch, log)
	} else {
		vs, err = openReadOnlyVectorStore(cfg, s, branch, log)
	}
	return vs, func() {
		if vs != nil {
			vs.Close()
		}
	}, err
}
