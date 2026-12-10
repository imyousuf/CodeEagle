// Package cli implements the command-line interface for CodeEagle.
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/cli/codeverbs"
	"github.com/imyousuf/CodeEagle/internal/config"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var (
	cfgFile     string
	verbose     bool
	dbPath      string
	projectName string
	branchName  string
)

// rootCmd is the base command.
var rootCmd = &cobra.Command{
	Use:   "codeeagle",
	Short: "CodeEagle - Codebase knowledge graph and AI-powered code intelligence",
	Long: `CodeEagle watches codebases (monorepos, multi-repo setups, or combinations),
builds a knowledge graph of source code and documentation, and exposes
non-coding AI agents for planning, designing, and code review — all grounded
in deep codebase understanding.

Commands:
  init       Initialize a .CodeEagle/ project directory
  config     Project configuration; config KEY shows where an env key is read
  watch      Start watching and building/updating the knowledge graph
  status     Show indexing status and graph stats
  agent      Interact with AI agents (plan, design, review)
  query      Query the knowledge graph
  metrics    Show code quality metrics`,
	SilenceUsage:  true,
	SilenceErrors: true,
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		if err := validateLayerBranch(branchName); err != nil {
			return err
		}
		// Skip auto-update check for update and version commands
		if cmd.Name() == "update" || cmd.Name() == "version" {
			return nil
		}
		CheckAndAutoUpdate()
		return nil
	},
}

// Execute runs the root command.
func Execute() error {
	return rootCmd.Execute()
}

func init() {
	cobra.OnInitialize(initConfig)

	// Persistent flags (available to all subcommands)
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default: .CodeEagle/config.yaml)")
	rootCmd.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "verbose output")
	rootCmd.PersistentFlags().StringVar(&dbPath, "db-path", "", "path for the graph database")
	rootCmd.PersistentFlags().StringVar(&branchName, "branch", "", "read a committed branch view without checkout")
	rootCmd.PersistentFlags().StringVarP(&projectName, "project-name", "p", "", "project name (looks up in ~/.codeeagle.conf registry)")

	// Bind flags to viper
	bindFlag := func(key, flag string) {
		if err := viper.BindPFlag(key, rootCmd.PersistentFlags().Lookup(flag)); err != nil {
			panic(fmt.Sprintf("failed to bind %s flag: %v", flag, err))
		}
	}
	bindFlag("config_file", "config")
	bindFlag("project_name", "project-name")

	// Add subcommands
	verbCmds := codeverbs.Commands(func(ctx context.Context, op string, payload json.RawMessage) (json.RawMessage, error) {
		cfg, err := config.LoadForReading()
		if err != nil {
			return nil, err
		}
		return dispatchCodeVerb(ctx, cfg, op, payload)
	})
	rootCmd.AddCommand(mergeConfigVerb(verbCmds)...)
	rootCmd.AddCommand(newInitCmd())
	rootCmd.AddCommand(newWatchCmd())
	rootCmd.AddCommand(newStatusCmd())
	rootCmd.AddCommand(newAgentCmd())
	rootCmd.AddCommand(newQueryCmd())
	rootCmd.AddCommand(newMetricsCmd())
	rootCmd.AddCommand(newLLMTestCmd())
	rootCmd.AddCommand(newCompletionCmd())
	rootCmd.AddCommand(newSyncCmd())
	rootCmd.AddCommand(newIndexCmd())
	rootCmd.AddCommand(newSummarizeCmd())
	rootCmd.AddCommand(newLinkCmd())
	rootCmd.AddCommand(newHookCmd())
	rootCmd.AddCommand(newBackpopPathsCmd())
	rootCmd.AddCommand(newBackpopCmd())
	rootCmd.AddCommand(newPruneCmd())
	rootCmd.AddCommand(newRelationsCmd())
	rootCmd.AddCommand(newFindCmd())
	rootCmd.AddCommand(newBriefCmd())
	rootCmd.AddCommand(newShowCmd())
	rootCmd.AddCommand(newMCPCmd())
	rootCmd.AddCommand(newGuideCmd())
	rootCmd.AddCommand(newVersionCmd())
	rootCmd.AddCommand(newUpdateCmd())
	rootCmd.AddCommand(newVectorIndexCmd())
	rootCmd.AddCommand(newRagCmd())
	queueCmd := newQueueCmd()
	queueCmd.AddCommand(newEnrichmentRunCmd())
	rootCmd.AddCommand(queueCmd)
	rootCmd.AddCommand(newMeetingsCmd())
	rootCmd.AddCommand(newWorkerCmd())
	rootCmd.AddCommand(newServiceCmd())

	// Conditionally register faces commands (requires -tags faces build).
	if registerFacesCmd != nil {
		registerFacesCmd(rootCmd)
	}

}

// initConfig reads in config file and ENV variables if set.
func initConfig() {
	if cfgFile != "" {
		viper.SetConfigFile(cfgFile)
	}
}
