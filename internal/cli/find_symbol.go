package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/imyousuf/CodeEagle/internal/answer"
	"github.com/imyousuf/CodeEagle/internal/cli/timings"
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
	var limit, budget int
	var fresh, asJSON, showTests, ids bool
	c := &cobra.Command{
		Use:   method + " <name>...",
		Short: "Query symbols and their indexed relationships",
		Long: `Print where a symbol is defined, referenced, called, or implemented.

Text is the default. Paths are repo-relative, node IDs are omitted, each
source line is trimmed to 100 characters, a file with more than three hits
keeps three and collapses the rest, and test sites fold into one line.
The default budget is 2000 characters. Several names, or one comma-separated
list, are answered in one call.

--json prints the historical JSON object. --tests lists test sites.
--ids prints node IDs. --budget and --limit expand a truncated answer.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var timer *timings.QueryRecorder
			if timings.Enabled(verbose) {
				timer = timings.NewSymbol()
				defer func() { fmt.Fprintf(cmd.ErrOrStderr(), "symbols client %s %s\n", method, timer.Finish().Line()) }()
			}
			timer.Start("prepare")
			names := answer.SplitNames(args)
			if len(names) == 0 {
				return fmt.Errorf("name is required")
			}
			cfg, err := config.LoadForReading()
			if err != nil {
				return err
			}
			timer.Start("acquire")
			store := symbolReader(cfg)
			defer store.Close()
			ctx := daemon.WithFresh(cmd.Context(), fresh)
			// The client resolve phase includes RPC/owner acquisition; the
			// daemon's phase line separates its prepare/acquire/resolve work.
			timer.Start("resolve")
			// One name and --json is the historical encoder call, unchanged.
			if asJSON && len(names) == 1 {
				result, err := search.Symbols(ctx, store, search.SymbolRequest{Method: method, Name: names[0], Limit: limit})
				if err != nil {
					return err
				}
				timer.Start("render")
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			}
			var queries []answer.Query
			for _, name := range names {
				result, err := search.Symbols(ctx, store, search.SymbolRequest{Method: method, Name: name, Limit: limit})
				if err != nil {
					return err
				}
				q := answer.Query{Name: name, Result: result}
				if !asJSON && method != "find_symbol" {
					defs, err := search.Symbols(ctx, store, search.SymbolRequest{Method: "find_symbol", Name: name, Limit: 50})
					if err != nil {
						return err
					}
					if defs != nil {
						q.Defs = defs.Results
					}
				}
				queries = append(queries, q)
			}
			a := answer.Answer{Method: method, Queries: queries}
			timer.Start("render")
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(a.JSONResult())
			}
			tests := answer.TestsCollapse
			if showTests {
				tests = answer.TestsShow
			}
			var roots []string
			for _, repo := range cfg.Repositories {
				if repo.Path != "" {
					roots = append(roots, repo.Path)
				}
			}
			root := ""
			if len(roots) > 0 {
				root = roots[0]
			}
			return answer.Render(cmd.OutOrStdout(), a, answer.Opts{
				Budget: budget, Format: answer.FormatText, Root: root, Roots: roots,
				Tests: tests, IDs: ids, Limit: limit,
			})
		},
	}
	c.Flags().IntVar(&limit, "limit", 20, "maximum results per name (up to 200)")
	c.Flags().BoolVar(&fresh, "fresh", false, "index the caller's latest changes before answering")
	c.Flags().BoolVar(&asJSON, "json", false, "print the historical JSON object instead of compact text")
	c.Flags().IntVar(&budget, "budget", answer.DefaultBudget, "maximum characters of text output")
	c.Flags().BoolVar(&showTests, "tests", false, "list test sites instead of collapsing them")
	c.Flags().BoolVar(&ids, "ids", false, "include node IDs in text output")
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
