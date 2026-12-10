package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type commandConfigKey struct{}
type directLeaseKey struct{}
type freshKey struct{}

func freshVerb(cmd *cobra.Command) *cobra.Command {
	cmd.Flags().Bool("fresh", false, "index the caller's latest changes before answering")
	run := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		fresh, _ := c.Flags().GetBool("fresh")
		prior := c.Context()
		c.SetContext(context.WithValue(prior, freshKey{}, fresh))
		defer c.SetContext(prior)
		return run(c, args)
	}
	return cmd
}

type commandRequest struct {
	Path  []string
	Args  []string
	Flags map[string]string
}
type commandOutput struct{ Out, Err string }

func commandConfig(ctx context.Context) (*config.Config, error) {
	if cfg, ok := ctx.Value(commandConfigKey{}).(*config.Config); ok {
		return cfg, nil
	}
	if o, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
		return o.cfg, nil
	}
	return config.Load()
}
func commandStore(ctx context.Context, cfg *config.Config) (*embedded.BranchStore, string, error) {
	if _, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
		return ownerSyncStore(ctx, cfg, repoPaths(cfg))
	}
	if ctx.Value(directLeaseKey{}) != nil {
		return openRawReadStore(cfg)
	}
	return openReadOnlyBranchStore(cfg)
}

// routeCommand sends a whole read to the owner so multi-step commands retain
// their existing output and do not open competing Badger handles.
func routeCommand(cmd *cobra.Command, path ...string) *cobra.Command {
	if len(path) == 0 {
		path = []string{cmd.Name()}
	}
	for _, child := range cmd.Commands() {
		routeCommand(child, append(append([]string(nil), path...), child.Name())...)
	}
	run := cmd.RunE
	if run == nil {
		return cmd
	}
	cmd.Flags().Bool("fresh", false, "index the caller's latest changes before answering")
	cmd.RunE = func(c *cobra.Command, args []string) error {
		if c.Context().Value(daemonOwnerKey{}) != nil {
			return run(c, args)
		}
		cfg, err := commandConfig(c.Context())
		if err != nil {
			return err
		}
		if err := validateLayerBranch(selectedLayerBranch(c.Context())); err != nil {
			return err
		}
		connect := daemon.ConnectOrReadLock
		fresh, _ := c.Flags().GetBool("fresh")
		if path[0] == "sync" || fresh {
			connect = daemon.ConnectOrLock
		}
		client, lock, err := connect(c.Context(), cfg.ResolveDBPath(dbPath))
		if err != nil {
			return err
		}
		lazy := false
		if lock != nil && path[0] != "sync" && path[0] != "index" && (layerSyncEnabled(repoPaths(cfg)) || mixedLayerRoots(repoPaths(cfg))) {
			s, _, openErr := openRawReadStore(cfg)
			if openErr != nil {
				lock.Close()
				return openErr
			}
			lazy, err = needsLayerRead(c.Context(), s, cfg)
			s.Close()
			if err != nil {
				lock.Close()
				return err
			}
			if lazy && !fresh {
				lock.Close()
				client, lock, err = daemon.ConnectOrLock(c.Context(), cfg.ResolveDBPath(dbPath))
				if err != nil {
					return err
				}
			}
		}
		if lock != nil {
			defer lock.Close()
			if path[0] == "sync" {
				export, _ := c.Flags().GetBool("export")
				importing, _ := c.Flags().GetBool("import")
				if export || importing {
					lock.Close()
					return run(c, args)
				}
			}
			copy := *cfg
			copy.Graph.DBPath = lock.Path
			prior := c.Context()
			c.SetContext(context.WithValue(context.WithValue(prior, commandConfigKey{}, &copy), directLeaseKey{}, true))
			defer c.SetContext(prior)
			if (fresh || lazy) && path[0] != "sync" {
				log := func(string, ...any) {}
				capture := &backgroundCapture{}
				if err := RunSync(context.WithValue(c.Context(), captureKey{}, capture), &copy, repoPaths(&copy), false, false, log, log); err != nil {
					return err
				}
			}
			if err := run(c, args); err != nil {
				return err
			}
			if path[0] == "status" {
				return printLayerMigrationStatus(c.Context(), &copy, c.OutOrStdout())
			}
			return nil
		}
		request := commandRequest{Path: path, Args: args, Flags: map[string]string{}}
		c.Flags().Visit(func(f *pflag.Flag) { request.Flags[f.Name] = f.Value.String() })
		payload, err := json.Marshal(request)
		if err != nil {
			return err
		}
		view := ""
		if roots := repoPaths(cfg); len(roots) > 0 {
			view = roots[0]
		}
		selection := selectedLayerBranch(c.Context())
		if path[0] == "index" {
			selection = defaultIndexBranch(cfg)
		}
		reply, callErr := client.Call(c.Context(), daemon.Request{Operation: "command", ViewRoot: view, Payload: payload, Fresh: fresh, Branch: selection})
		if selection != "" && reply.Branch != selection && callErr == nil {
			return fmt.Errorf("daemon does not support the requested branch view")
		}
		var out commandOutput
		if len(reply.Payload) > 0 {
			if err := json.Unmarshal(reply.Payload, &out); err != nil {
				return err
			}
			fmt.Fprint(c.OutOrStdout(), out.Out)
			fmt.Fprint(c.ErrOrStderr(), out.Err)
		}
		if path[0] == "status" {
			printDaemonJobStatus(c.OutOrStdout(), reply)
		} else if fresh && reply.FileErrorCount > 0 {
			fmt.Fprintf(c.ErrOrStderr(), "Indexing completed with %d file errors; failed files will be retried.\n", reply.FileErrorCount)
			for _, failure := range reply.FileErrors {
				fmt.Fprintf(c.ErrOrStderr(), "  %s: %s\n", failure.Path, failure.Message)
			}
		}
		return callErr
	}
	return cmd
}

func serveCommand(ctx context.Context, cfg *config.Config, r daemon.Request) (json.RawMessage, error) {
	var request commandRequest
	if err := json.Unmarshal(r.Payload, &request); err != nil {
		return nil, err
	}
	if len(request.Path) == 0 {
		return nil, fmt.Errorf("missing command")
	}
	var cmd *cobra.Command
	switch request.Path[0] {
	case "query":
		cmd = newQueryCmd()
	case "rag":
		cmd = newRagCmd()
	case "status":
		cmd = newStatusCmd()
	case "sync":
		cmd = newSyncCmd()
	case "agent":
		cmd = newAgentCmd()
	case "index":
		if len(request.Path) != 2 || request.Path[1] != "export" {
			return nil, fmt.Errorf("only index export is supported by the daemon")
		}
		cmd = newIndexCmd()
	default:
		return nil, fmt.Errorf("unsupported command")
	}
	for _, part := range request.Path[1:] {
		var next *cobra.Command
		for _, child := range cmd.Commands() {
			if child.Name() == part {
				next = child
				break
			}
		}
		if next == nil {
			return nil, fmt.Errorf("unknown subcommand")
		}
		cmd = next
	}
	for key, value := range request.Flags {
		if key == "config" || key == "project-name" || key == "db-path" || key == "verbose" || key == "branch" {
			continue
		}
		if err := cmd.Flags().Set(key, value); err != nil {
			return nil, err
		}
	}
	if cmd.Args != nil {
		if err := cmd.Args(cmd, request.Args); err != nil {
			return nil, err
		}
	}
	if request.Path[0] == "sync" && (request.Flags["export"] == "true" || request.Flags["import"] == "true") {
		return nil, fmt.Errorf("graph import/export requires stopping the worker")
	}
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetContext(context.WithValue(ctx, commandConfigKey{}, cfg))
	if cmd.RunE == nil {
		return nil, fmt.Errorf("command requires a subcommand: %s", strings.Join(request.Path, " "))
	}
	err := cmd.RunE(cmd, request.Args)
	if err == nil && request.Path[0] == "status" {
		err = printLayerMigrationStatus(ctx, cfg, &out)
	}
	payload, encodeErr := json.Marshal(commandOutput{Out: out.String(), Err: stderr.String()})
	if err == nil {
		err = encodeErr
	}
	return payload, err
}
