package cli

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
)

func commandAgentVectors(ctx context.Context, cfg *config.Config, s *embedded.BranchStore, branch string) (*vectorstore.VectorStore, func()) {
	if o, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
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

func commandVectors(ctx context.Context, cfg *config.Config, s *embedded.BranchStore, branch string, write bool, log func(string, ...any)) (*vectorstore.VectorStore, func(), error) {
	if o, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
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
