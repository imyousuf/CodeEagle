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
	cmd.RunE = func(c *cobra.Command, args []string) error {
		if c.Context().Value(daemonOwnerKey{}) != nil {
			return run(c, args)
		}
		cfg, err := commandConfig(c.Context())
		if err != nil {
			return err
		}
		connect := daemon.ConnectOrReadLock
		if path[0] == "sync" {
			connect = daemon.ConnectOrLock
		}
		client, lock, err := connect(c.Context(), cfg.ResolveDBPath(dbPath))
		if err != nil {
			return err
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
			return run(c, args)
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
		reply, callErr := client.Call(c.Context(), daemon.Request{Operation: "command", ViewRoot: view, Payload: payload})
		var out commandOutput
		if len(reply.Payload) > 0 {
			if err := json.Unmarshal(reply.Payload, &out); err != nil {
				return err
			}
			fmt.Fprint(c.OutOrStdout(), out.Out)
			fmt.Fprint(c.ErrOrStderr(), out.Err)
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
		if key == "config" || key == "project-name" || key == "db-path" || key == "verbose" {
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
	payload, encodeErr := json.Marshal(commandOutput{Out: out.String(), Err: stderr.String()})
	if err == nil {
		err = encodeErr
	}
	return payload, err
}
