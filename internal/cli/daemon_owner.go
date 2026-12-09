package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/imyousuf/CodeEagle/internal/cli/codeverbs"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/daemon/postings"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/queue"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
)

// daemonOwner lives in cli so command handlers and RunSync can be injected
// without the transport depending on CLI or the worker importing CLI.
type daemonOwner struct {
	summaryModels sync.Mutex
	summaryQueue  *queue.Store
	cfg           *config.Config
	graph         *embedded.BranchStore
	postings      *postings.Index
	vectors       *vectorstore.VectorStore
	lock          *daemon.Lock
	server        *daemon.Server
	scheduler     *daemon.Scheduler
	write         sync.Mutex
	lazyMu        sync.Mutex
	lazyFlights   map[string]*lazyFlight
	maintenance   layerMaintenance
	close         sync.Once
	// Set before Serve: RunSync and request-level command adapters are wired
	// here, while the transport and graph client remain independent of Cobra.
	index    func(context.Context, *config.Config, []string) error
	meetings func(context.Context, *config.Config) error
	command  func(context.Context, *config.Config, daemon.Request) (json.RawMessage, error)
}
type daemonOwnerKey struct{}

func openDaemonOwner(cfg *config.Config) (*daemonOwner, error) {
	lock, err := daemon.TryLock(cfg.ResolveDBPath(""))
	if err != nil {
		return nil, err
	}
	copy := *cfg
	copy.Graph.DBPath = lock.Path
	graph, _, err := embedded.OpenReadWriteWithScopes(&copy, repoPaths(&copy), "", embedded.MeetingScope, embedded.RelationScope)
	if err != nil {
		lock.Close()
		return nil, err
	}
	index, err := postings.New(context.Background(), graph)
	if err != nil {
		graph.Close()
		lock.Close()
		return nil, err
	}
	qs, err := queue.Open(filepath.Join(copy.ConfigDir, "queue.db"))
	if err != nil {
		index.Close()
		graph.Close()
		lock.Close()
		return nil, err
	}
	return &daemonOwner{cfg: &copy, graph: graph, postings: index, lock: lock, summaryQueue: qs}, nil
}
func (o *daemonOwner) serve(ctx context.Context) error {
	if err := o.startScheduler(ctx); err != nil {
		return err
	}
	server, err := daemon.Serve(ctx, o.lock, o.cfg.ConfigDir, o.handle)
	if err != nil {
		return err
	}
	o.server = server
	return nil
}
func (o *daemonOwner) Close() {
	o.close.Do(func() {
		if o.server != nil {
			o.server.Close()
		}
		if o.scheduler != nil {
			o.scheduler.Close()
		}
		if o.vectors != nil {
			o.vectors.Close()
		}
		if o.postings != nil {
			o.postings.Close()
		}
		if o.summaryQueue != nil {
			o.summaryQueue.Close()
		}
		o.graph.Close()
		o.lock.Close()
	})
}

// viewConfig accepts only views of a configured repository. A local socket
// request cannot redirect the owner into an arbitrary unconfigured directory.
func (o *daemonOwner) viewConfig(r daemon.Request) (*config.Config, error) {
	cfg := *o.cfg
	cfg.Repositories = append([]config.RepositoryConfig(nil), o.cfg.Repositories...)
	if r.ViewRoot == "" {
		return &cfg, nil
	}
	// Non-git repositories have no common directory. They may still request
	// their configured root, but cannot retarget it to another directory.
	for _, repo := range cfg.Repositories {
		known, e1 := filepath.EvalSymlinks(repo.Path)
		requested, e2 := filepath.EvalSymlinks(r.ViewRoot)
		if e1 == nil && e2 == nil && known == requested {
			if _, err := gitutil.ResolveIdentity(repo.Path); err != nil && r.RepositoryID == "" {
				return &cfg, nil
			}
		}
	}
	id, err := gitutil.ResolveIdentity(r.ViewRoot)
	if err != nil {
		return nil, err
	}
	if r.RepositoryID != "" && r.RepositoryID != id.RepositoryID {
		return nil, errors.New("repository identity does not match view")
	}
	matched := false
	for i, repo := range cfg.Repositories {
		known, err := gitutil.ResolveIdentity(repo.Path)
		if err == nil && known.CommonDir == id.CommonDir {
			cfg.Repositories[i].Path = id.Root
			matched = true
		}
	}
	if !matched {
		return nil, errors.New("view is not part of this owner's configured repositories")
	}
	return &cfg, nil
}

func (o *daemonOwner) handleOperation(ctx context.Context, r daemon.Request) (daemon.Response, error) {
	ctx = context.WithValue(ctx, layerBranchKey{}, r.Branch)
	result := daemon.Response{Version: daemon.Version}
	if r.Operation == "ping" {
		return result, nil
	}
	cfg, err := o.viewConfig(r)
	if err != nil {
		return result, err
	}
	store, branch, err := layerReadView(ctx, o.graph, repoPaths(cfg))
	if err != nil {
		return result, err
	}
	return o.handlePreparedOperation(ctx, r, cfg, store, branch)
}

// Scheduling already validated the config and acquired the view. Reuse that
// view inside the request snapshot instead of repeating Git discovery.
func (o *daemonOwner) handlePreparedOperation(ctx context.Context, r daemon.Request, cfg *config.Config, store *embedded.BranchStore, branch string) (daemon.Response, error) {
	result := daemon.Response{Version: daemon.Version, View: branch}
	var err error
	ctx = context.WithValue(ctx, daemonOwnerKey{}, o)
	switch r.Operation {
	case "summarize":
		var request packageSummaryRequest
		if e := json.Unmarshal(r.Payload, &request); e != nil {
			return result, e
		}
		command := newSummarizeCmd()
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&out)
		args := []string{}
		if request.Package != "" {
			args = append(args, "--package", request.Package)
		}
		if request.Force {
			args = append(args, "--force")
		}
		command.SetArgs(args)
		e := command.ExecuteContext(context.WithValue(ctx, commandConfigKey{}, cfg))
		if e != nil {
			return result, e
		}
		result.Payload, err = json.Marshal(out.String())
	case "find_symbol", "refs", "callers", "impls":
		var request search.SymbolRequest
		if err := json.Unmarshal(r.Payload, &request); err != nil {
			return result, err
		}
		request.Method = r.Operation
		symCtx := ctx
		if r.Operation == "callers" {
			symCtx = embedded.WithIncomingCallsOnly(ctx)
		}
		symbols, e := search.Symbols(symCtx, store, request)
		if e != nil {
			return result, e
		}
		result.Payload, err = json.Marshal(symbols)
	case "vector_meta":
		if o.vectors == nil {
			result.Payload = json.RawMessage("null")
		} else {
			result.Payload, err = json.Marshal(o.vectors.Meta())
		}
	case "vector_search":
		if o.vectors == nil {
			return result, errors.New("no vector index")
		}
		var request struct {
			Query string
			Limit int
		}
		if err := json.Unmarshal(r.Payload, &request); err != nil {
			return result, err
		}
		hits, e := (ownerVectorView{VectorSearcher: o.vectors, graph: store}).Search(ctx, request.Query, request.Limit)
		if e != nil {
			return result, e
		}
		result.Payload, err = json.Marshal(hits)
	case "graph":
		var request daemon.GraphRequest
		if err := json.Unmarshal(r.Payload, &request); err != nil {
			return result, err
		}
		result.Payload, err = daemon.HandleGraph(ctx, store, request)
	case "index":
		if o.index == nil {
			return result, errors.New("index handler is not configured")
		}
		o.write.Lock()
		defer o.write.Unlock()
		err = o.index(ctx, cfg, r.Paths)
	case "query":
		var filter daemon.WireFilter
		if len(r.Payload) > 0 {
			if err := json.Unmarshal(r.Payload, &filter); err != nil {
				return result, err
			}
		}
		result.Payload, err = daemon.HandleGraph(ctx, store, daemon.GraphRequest{Method: "query", Filter: filter})
	case "status":
		result.Payload, err = daemon.HandleGraph(ctx, store, daemon.GraphRequest{Method: "stats"})
	case "rag":
		var request struct {
			Query string
			Limit int
		}
		if err := json.Unmarshal(r.Payload, &request); err != nil {
			return result, err
		}
		var vectors search.VectorSearcher = noVectors{}
		if o.vectors != nil {
			vectors = o.vectors
		}
		hits, e := search.Hybrid(ctx, store, vectors, request.Query, search.HybridOptions{Limit: request.Limit})
		err = e
		if err == nil {
			result.Payload, err = json.Marshal(hits)
		}
	case "find", "brief", "show", "command":
		if r.Operation == "command" {
			var request commandRequest
			if e := json.Unmarshal(r.Payload, &request); e != nil {
				return result, e
			}
			if len(request.Path) > 0 && request.Path[0] == "sync" {
				o.write.Lock()
				defer o.write.Unlock()
			}
			result.Payload, err = serveCommand(ctx, cfg, r)
			return result, err
		}
		if r.Operation != "command" {
			var request verbRequest
			if err := json.Unmarshal(r.Payload, &request); err != nil {
				return result, err
			}
			if request.Method == "" {
				request.Method = r.Operation
			}
			local := newVerbs(cfg)
			local.local = true
			local.injected = store
			local.branch = branch
			local.searcher = noVectors{}
			if o.vectors != nil {
				local.searcher = ownerVectorView{VectorSearcher: o.vectors, graph: store}
			}
			out, e := local.runRequest(ctx, request)
			err = e
			if err == nil {
				result.Payload, err = json.Marshal(out)
			}
			return result, err
		}
		if o.command == nil {
			return result, errors.New("command handler is not configured")
		}
		result.Payload, err = o.command(ctx, cfg, r)
	case "wait":
		return result, errors.New("generation waits require the p2-snapshot protocol handler")
	default:
		if verb, ok := codeverbs.Lookup(r.Operation); ok {
			vctx := codeverbs.WithView(ctx, repoPaths(cfg), r.Branch)
			vs, done := verbVectors(ctx, cfg, store, branch, r.Operation)
			defer done()
			if vs != nil {
				vctx = codeverbs.WithVectors(vctx, vs)
			}
			result.Payload, err = verb.Handle(vctx, store, r.Payload)
			return result, err
		}
		return result, fmt.Errorf("unknown daemon operation %q", r.Operation)
	}
	return result, err
}

// dispatchCodeVerb keeps each multi-step verb in one owner snapshot, or one
// directly leased snapshot when no daemon is running. CLI and MCP share it.
func dispatchCodeVerb(ctx context.Context, cfg *config.Config, op string, payload json.RawMessage) (json.RawMessage, error) {
	verb, ok := codeverbs.Lookup(op)
	if !ok {
		return nil, fmt.Errorf("unknown code verb %q", op)
	}
	selection := selectedLayerBranch(ctx)
	if err := validateLayerBranch(selection); err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, layerBranchKey{}, selection)
	var request codeverbs.Request
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	fresh := request.Fresh
	for attempt := 0; attempt < 3; attempt++ {
		connect := daemon.ConnectOrReadLock
		if fresh {
			connect = daemon.ConnectOrLock
		}
		client, lease, err := connect(ctx, cfg.ResolveDBPath(dbPath))
		if err != nil {
			return nil, err
		}
		if client != nil {
			view := ""
			if roots := repoPaths(cfg); len(roots) > 0 {
				view = roots[0]
			}
			reply, err := client.Call(ctx, daemon.Request{Operation: op, ViewRoot: view, Branch: selection, Fresh: request.Fresh, Payload: payload})
			if err == nil && selection != "" && reply.Branch != selection {
				return nil, fmt.Errorf("daemon does not support requested branch view")
			}
			return reply.Payload, err
		}
		if fresh {
			copy := *cfg
			copy.Graph.DBPath = lease.Path
			quiet := func(string, ...any) {}
			syncCtx := context.WithValue(context.WithValue(ctx, directLeaseKey{}, true), captureKey{}, &backgroundCapture{})
			if err := RunSync(syncCtx, &copy, repoPaths(&copy), false, false, quiet, quiet); err != nil {
				lease.Close()
				return nil, err
			}
		}
		store, _, err := openRawReadStore(cfg)
		if err != nil {
			lease.Close()
			return nil, err
		}
		needed, err := needsLayerRead(ctx, store, cfg)
		if err != nil {
			store.Close()
			lease.Close()
			return nil, err
		}
		if needed && !fresh {
			store.Close()
			lease.Close()
			fresh = true
			continue
		}
		view, _, err := layerReadView(ctx, store, repoPaths(cfg))
		if err != nil {
			store.Close()
			lease.Close()
			return nil, err
		}
		var out json.RawMessage
		err = view.Snapshot(ctx, func(snapshot context.Context) error {
			handleCtx := codeverbs.WithView(snapshot, repoPaths(cfg), selection)
			vs, done := verbVectors(snapshot, cfg, view, selection, op)
			defer done()
			if vs != nil {
				handleCtx = codeverbs.WithVectors(handleCtx, vs)
			}
			var e error
			out, e = verb.Handle(handleCtx, view, payload)
			if e != nil {
				return e
			}
			generation, e := view.Generation(snapshot)
			if e != nil {
				return e
			}
			root := cfg.ResolveDBPath(dbPath)
			if paths := repoPaths(cfg); len(paths) > 0 {
				root = paths[0]
			}
			root, e = filepath.Abs(root)
			if e != nil {
				return e
			}
			if p, e := filepath.EvalSymlinks(root); e == nil {
				root = p
			}
			if selection != "" {
				root += "#branch=" + selection
			}
			job, e := view.Job(snapshot, root)
			if e != nil {
				return e
			}
			out, e = codeverbs.Stamp(op, out, root, generation, job.PendingEmbeddings)
			return e
		})
		store.Close()
		lease.Close()
		return out, err
	}
	return nil, fmt.Errorf("view changed during code verb acquisition; retry")
}

// ownerSyncStore is the RunSync seam: an owner returns a borrowed scoped view
// whose Close leaves the real handle open. The existing non-owner path is kept
// until RunSync is wired to hold the daemon lock for its complete operation.
func ownerSyncStore(ctx context.Context, cfg *config.Config, paths []string) (*embedded.BranchStore, string, error) {
	owner, _ := ctx.Value(daemonOwnerKey{}).(*daemonOwner)
	if owner == nil {
		return nil, "", errors.New("sync context has no database owner")
	}
	branch, _, err := layerReadScopes(ctx, paths)
	if err != nil {
		return nil, "", err
	}
	database, err := daemon.CanonicalDatabase(cfg.ResolveDBPath(""))
	if err != nil {
		return nil, "", err
	}
	if database != owner.lock.Path {
		return nil, "", errors.New("sync database differs from owner")
	}
	view, _, err := layerReadView(ctx, owner.graph, paths)
	return view, branch, err
}
