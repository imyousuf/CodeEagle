package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/relations"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// The cache contains only read-only library data. Per-call Store/Speakers
// pointers are set on a shallow library copy, never on this cached instance.
type verbCache struct {
	lib     *relations.Library
	stamp   time.Time
	viewKey string
}
type verbRequest struct {
	Method, Target, Since string
	Budget, From          int
}

func (v *verbs) dispatch(ctx context.Context, request verbRequest) (string, error) {
	selection := selectedLayerBranch(ctx)
	if err := validateLayerBranch(selection); err != nil {
		return "", err
	}
	fresh, _ := ctx.Value(freshKey{}).(bool)
	connect := daemon.ConnectOrReadLock
	if fresh {
		connect = daemon.ConnectOrLock
	}
	client, lock, err := connect(ctx, v.cfg.ResolveDBPath(dbPath))
	if err != nil {
		if errors.Is(err, daemon.ErrOwned) {
			if cached := v.cache.Load(); cached != nil && selection == "" && !layerSyncEnabled(repoPaths(v.cfg)) && !mixedLayerRoots(repoPaths(v.cfg)) {
				copy := *cached.lib
				local := newVerbs(v.cfg)
				local.local = true
				local.cachedOnly = true
				local.lib = &copy
				return local.runRequest(ctx, request)
			}
			return "", embedded.ErrBusy
		}
		return "", err
	}
	lazy := false
	if lock != nil && (layerSyncEnabled(repoPaths(v.cfg)) || mixedLayerRoots(repoPaths(v.cfg))) {
		s, _, openErr := openRawReadStore(v.cfg)
		if openErr != nil {
			lock.Close()
			return "", openErr
		}
		lazy, err = needsLayerRead(ctx, s, v.cfg)
		s.Close()
		if err != nil {
			lock.Close()
			return "", err
		}
		if lazy && !fresh {
			lock.Close()
			client, lock, err = daemon.ConnectOrLock(ctx, v.cfg.ResolveDBPath(dbPath))
			if err != nil {
				return "", err
			}
		}
	}
	if client != nil {
		payload, err := json.Marshal(request)
		if err != nil {
			return "", err
		}
		op := request.Method
		if op == "brief_json" || op == "all_briefs" {
			op = "brief"
		}
		roots := repoPaths(v.cfg)
		view := ""
		if len(roots) > 0 {
			view = roots[0]
		}
		response, err := client.Call(ctx, daemon.Request{Operation: op, ViewRoot: view, Payload: payload, Fresh: fresh, Branch: selection})
		if err != nil {
			return "", err
		}
		if selection != "" && response.Branch != selection {
			return "", fmt.Errorf("daemon does not support the requested branch view")
		}
		var out string
		err = json.Unmarshal(response.Payload, &out)
		return out, err
	}
	defer lock.Close()
	if fresh || lazy {
		cfg := *v.cfg
		cfg.Graph.DBPath = lock.Path
		log := func(string, ...any) {}
		syncCtx := context.WithValue(context.WithValue(ctx, directLeaseKey{}, true), captureKey{}, &backgroundCapture{})
		if err := RunSync(syncCtx, &cfg, repoPaths(&cfg), false, false, log, log); err != nil {
			return "", err
		}
	}
	local := newVerbs(v.cfg)
	local.local = true
	if cached := v.cache.Load(); cached != nil {
		copy := *cached.lib
		local.lib = &copy
		local.stamp = cached.stamp
		local.viewKey = cached.viewKey
	}
	defer func() {
		if local.lib != nil {
			copy := *local.lib
			copy.Store = nil
			copy.Speakers = nil
			v.cache.Store(&verbCache{lib: &copy, stamp: local.stamp, viewKey: local.viewKey})
		}
		local.Close()
	}()
	return local.runRequest(ctx, request)
}
func (v *verbs) runRequest(ctx context.Context, request verbRequest) (string, error) {
	switch request.Method {
	case "find":
		return v.Find(ctx, request.Target)
	case "brief":
		return v.Brief(ctx, request.Target, request.Budget, request.Since)
	case "brief_json":
		return v.BriefJSON(ctx, request.Target)
	case "all_briefs":
		var out bytes.Buffer
		err := v.AllBriefsJSON(ctx, &out)
		return out.String(), err
	case "show":
		return v.Show(ctx, request.Target, request.From)
	default:
		return "", daemon.ErrReadOnly
	}
}

// Re-resolve vector hits against the caller's scoped graph. The shared vector
// handle retains its own graph pointer; one request never mutates another's.
type ownerVectorView struct {
	search.VectorSearcher
	graph graph.Store
}

func (v ownerVectorView) VectorMatches(ctx context.Context, node *graph.Node) (bool, error) {
	validator, ok := v.VectorSearcher.(interface {
		VectorMatches(context.Context, *graph.Node) (bool, error)
	})
	if !ok {
		return false, nil
	}
	return validator.VectorMatches(ctx, node)
}

func (v ownerVectorView) Search(ctx context.Context, query string, limit int) ([]search.Hit, error) {
	hits, err := v.VectorSearcher.Search(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	out := make([]search.Hit, 0, len(hits))
	for _, hit := range hits {
		if hit.Node == nil {
			continue
		}
		node, err := v.graph.GetNode(ctx, hit.Node.ID)
		if err != nil {
			continue
		}
		if scoped, ok := v.graph.(*embedded.BranchStore); ok {
			layered, err := scoped.HasLayers(ctx)
			if err != nil {
				return nil, err
			}
			if layered {
				masked, err := scoped.LayerOwnsPath(ctx, node.FilePath)
				if err != nil {
					return nil, err
				}
				if masked {
					continue
				}
				valid, err := v.VectorMatches(ctx, node)
				if err != nil {
					return nil, err
				}
				if !valid {
					continue
				}
			}
		}
		hit.Node = node
		out = append(out, hit)
	}
	return out, nil
}
