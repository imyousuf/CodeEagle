package cli

import (
	"context"
	"encoding/json"
	"path/filepath"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/spf13/cobra"
)

func init() {
	for _, method := range []string{"find_symbol", "refs", "callers", "impls"} {
		rootCmd.AddCommand(newSymbolCmd(method))
	}
}

func newSymbolCmd(method string) *cobra.Command {
	var limit int
	var fresh bool
	c := &cobra.Command{Use: method + " <name-or-id>", Short: "Query symbols and their indexed relationships", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.LoadForReading()
		if err != nil {
			return err
		}
		store := symbolReader(cfg)
		defer store.Close()
		result, err := search.Symbols(daemon.WithFresh(cmd.Context(), fresh), store, search.SymbolRequest{Method: method, Name: args[0], Limit: limit})
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}
	c.Flags().IntVar(&limit, "limit", 20, "maximum results (up to 200)")
	c.Flags().BoolVar(&fresh, "fresh", false, "index the caller's latest changes before answering")
	return c
}

func symbolReader(cfg *config.Config) graph.Store {
	store := daemonReadStore(cfg).(*daemon.ReadStore)
	store.SymbolFallback = func(ctx context.Context, g graph.Store, r search.SymbolRequest) (*search.SymbolResult, error) {
		s := g.(*embedded.BranchStore)
		view := store.ViewRoot
		if view == "" {
			view = store.Database
		}
		view, err := filepath.Abs(view)
		if err != nil {
			return nil, err
		}
		if canonical, e := filepath.EvalSymlinks(view); e == nil {
			view = canonical
		}
		var result *search.SymbolResult
		err = s.Snapshot(ctx, func(ctx context.Context) error {
			var e error
			result, e = search.Symbols(ctx, s, r)
			if e != nil {
				return e
			}
			job, e := s.Job(ctx, view)
			if e != nil {
				return e
			}
			result.View = view
			result.PendingEmbeddings = job.PendingEmbeddings
			return nil
		})
		return result, err
	}
	return store
}
