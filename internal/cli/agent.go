package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/imyousuf/CodeEagle/internal/agents"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/pkg/llm"

	// Register LLM providers so their init() functions run.
	internalllm "github.com/imyousuf/CodeEagle/internal/llm"
)

// agentLogger returns a logger function that writes to stderr, suitable for agent verbose output.
func agentLogger() func(format string, args ...any) {
	return func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
}

// setClientVerbose enables verbose logging on the LLM client if it supports
// the SetVerbose method (e.g., Claude CLI client).
func setClientVerbose(client llm.Client, logger func(format string, args ...any)) {
	type verboseSetter interface {
		SetVerbose(bool, func(format string, args ...any))
	}
	if vs, ok := client.(verboseSetter); ok {
		vs.SetVerbose(true, logger)
	}
}

func newAgentCmd() *cobra.Command {
	agentCmd := &cobra.Command{
		Use:   "agent",
		Short: "Interact with AI agents (plan, design, review, ask)",
		Long: `Interact with AI agents grounded in the codebase knowledge graph.

Available agents:
  plan     Planning agent for impact analysis, dependency mapping, and scope estimation
  design   Design agent for architecture review and pattern recognition
  review   Code review agent for diff review and convention checking
  ask      General-purpose Q&A agent for freeform questions about the codebase`,
	}

	agentCmd.AddCommand(newAgentPlanCmd())
	agentCmd.AddCommand(newAgentDesignCmd())
	agentCmd.AddCommand(newAgentReviewCmd())
	agentCmd.AddCommand(newAgentAskCmd())

	return routeCommand(agentCmd)
}

// createLLMClient creates an LLM client from the config and environment.
func createLLMClient(cfg *config.Config) (llm.Client, error) {
	// The configured key first: it is what the documentation tells people to
	// set, and for any provider other than Anthropic it is the only way to
	// supply one. Reading only the environment variable meant `agents.api_key`
	// was accepted, expanded, and then silently dropped -- which fails as
	// "API key is required" while the key sits right there in the file.
	apiKey := cfg.Agents.APIKey
	if apiKey == "" {
		apiKey = os.Getenv("ANTHROPIC_API_KEY")
	}

	provider := cfg.Agents.LLMProvider
	if provider == "" {
		provider = "anthropic"
	}

	// Auto-detect Claude CLI when Anthropic is configured but no API key is set.
	if (provider == "" || provider == "anthropic") && apiKey == "" {
		if path := internalllm.FindClaudeCLI(); path != "" {
			provider = "claude-cli"
		}
	}

	model := cfg.Agents.Model

	project := cfg.Agents.Project
	if project == "" {
		project = os.Getenv("GOOGLE_CLOUD_PROJECT")
	}

	location := cfg.Agents.Location

	client, err := llm.NewClient(llm.Config{
		Provider:        provider,
		Model:           model,
		APIKey:          apiKey,
		BaseURL:         cfg.Agents.BaseURL,
		Project:         project,
		Location:        location,
		CredentialsFile: cfg.Agents.CredentialsFile,
	})
	if err != nil {
		return nil, fmt.Errorf("create LLM client: %w", err)
	}

	return client, nil
}

func newAgentPlanCmd() *cobra.Command {
	var maxIterations int

	cmd := &cobra.Command{
		Use:   "plan [query]",
		Short: "Ask the planning agent a question",
		Long: `Ask the planning agent a question about the codebase.

When the LLM provider supports tool calling, the planner uses an agentic loop
where it iteratively queries the knowledge graph using tools. Otherwise, it
falls back to single-turn keyword-based context selection.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := commandConfig(cmd.Context())
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			client, err := createLLMClient(cfg)
			if err != nil {
				return err
			}
			defer client.Close()

			// Forward config file path to Claude CLI for MCP subprocess.
			// Always resolve and pass the config file so the MCP subprocess
			// can find the project config regardless of its working directory.
			if setter, ok := client.(interface{ SetConfigFile(string) }); ok {
				resolvedCfg := cfgFile
				if resolvedCfg == "" && cfg.ConfigDir != "" {
					resolvedCfg = filepath.Join(cfg.ConfigDir, config.ProjectConfigFile)
				}
				if resolvedCfg != "" {
					setter.SetConfigFile(resolvedCfg)
				}
			}

			store, currentBranch, err := commandStore(cmd.Context(), cfg)
			if err != nil {
				return err
			}

			var repoPaths []string
			for _, repo := range cfg.Repositories {
				repoPaths = append(repoPaths, repo.Path)
			}
			ctxBuilder := agents.NewContextBuilder(store, repoPaths...)

			// Open vector store for RAG-optimized queries.
			var plannerOpts []agents.PlannerOption
			vs, closeVectors := commandAgentVectors(cmd.Context(), cfg, store, currentBranch)
			defer closeVectors()
			if vs != nil {
				plannerOpts = append(plannerOpts, agents.WithVectorStore(vs))
				// Vector ownership is released by closeVectors.
			}

			planner := agents.NewPlanner(client, ctxBuilder, repoPaths, plannerOpts...)
			if verbose {
				logger := agentLogger()
				planner.SetVerbose(true, logger)
				// For API providers: tool calls happen in-process, log directly.
				// For Claude CLI: setClientVerbose triggers --log file + tailing.
				planner.SetToolLogger(logger)
				setClientVerbose(client, logger)
			}

			if maxIterations > 0 {
				planner.SetMaxIterations(maxIterations)
			}

			// For claude-cli provider, the agentic loop runs in a subprocess
			// that opens the DB via MCP serve. Close the store to release the
			// BadgerDB lock so the subprocess can access the database.
			if client.Provider() == "claude-cli" {
				store.Close()
			} else {
				defer store.Close()
			}

			query := strings.Join(args, " ")
			resp, err := planner.Ask(context.Background(), query)
			if err != nil {
				return fmt.Errorf("planner query failed: %w", err)
			}

			fmt.Fprintln(cmd.OutOrStdout(), resp)
			return nil
		},
	}

	cmd.Flags().IntVar(&maxIterations, "max-iterations", 0, "maximum number of agentic tool-use iterations (0 = use default)")
	return cmd
}

func newAgentDesignCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "design [query]",
		Short: "Ask the design agent a question",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := commandConfig(cmd.Context())
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			client, err := createLLMClient(cfg)
			if err != nil {
				return err
			}
			defer client.Close()

			store, currentBranch, err := commandStore(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			defer store.Close()

			var repoPaths []string
			for _, repo := range cfg.Repositories {
				repoPaths = append(repoPaths, repo.Path)
			}
			ctxBuilder := agents.NewContextBuilder(store, repoPaths...)

			vs, closeVectors := commandAgentVectors(cmd.Context(), cfg, store, currentBranch)
			defer closeVectors()
			designer := agents.NewDesigner(client, ctxBuilder, vs)
			if verbose {
				designer.SetVerbose(true, agentLogger())
			}

			query := strings.Join(args, " ")
			resp, err := designer.Ask(context.Background(), query)
			if err != nil {
				return fmt.Errorf("designer query failed: %w", err)
			}

			fmt.Fprintln(cmd.OutOrStdout(), resp)
			return nil
		},
	}

	return cmd
}

func newAgentReviewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "review [query]",
		Short: "Ask the code review agent a question",
		Args:  cobra.MinimumNArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := commandConfig(cmd.Context())
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			client, err := createLLMClient(cfg)
			if err != nil {
				return err
			}
			defer client.Close()

			store, currentBranch, err := commandStore(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			defer store.Close()

			var repoPaths []string
			for _, repo := range cfg.Repositories {
				repoPaths = append(repoPaths, repo.Path)
			}
			ctxBuilder := agents.NewContextBuilder(store, repoPaths...)

			vs, closeVectors := commandAgentVectors(cmd.Context(), cfg, store, currentBranch)
			defer closeVectors()
			reviewer := agents.NewReviewer(client, ctxBuilder, vs)
			if verbose {
				reviewer.SetVerbose(true, agentLogger())
			}

			diff, _ := cmd.Flags().GetString("diff")
			if diff != "" {
				resp, err := reviewer.ReviewDiff(context.Background(), diff, repoPaths...)
				if err != nil {
					return fmt.Errorf("review diff failed: %w", err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), resp)
				return nil
			}

			if len(args) == 0 {
				return fmt.Errorf("provide a query or use --diff <ref>")
			}

			query := strings.Join(args, " ")
			resp, err := reviewer.Ask(context.Background(), query)
			if err != nil {
				return fmt.Errorf("reviewer query failed: %w", err)
			}

			fmt.Fprintln(cmd.OutOrStdout(), resp)
			return nil
		},
	}

	cmd.Flags().String("diff", "", "review changes in a git diff/PR reference")
	return cmd
}

func newAgentAskCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ask [query]",
		Short: "Ask a question about the indexed codebase",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := commandConfig(cmd.Context())
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			client, err := createLLMClient(cfg)
			if err != nil {
				return err
			}
			defer client.Close()

			store, currentBranch, err := commandStore(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			defer store.Close()

			var repoPaths []string
			for _, repo := range cfg.Repositories {
				repoPaths = append(repoPaths, repo.Path)
			}
			ctxBuilder := agents.NewContextBuilder(store, repoPaths...)

			vs, closeVectors := commandAgentVectors(cmd.Context(), cfg, store, currentBranch)
			defer closeVectors()
			asker := agents.NewAsker(client, ctxBuilder, vs, repoPaths...)
			if verbose {
				asker.SetVerbose(true, agentLogger())
			}

			query := strings.Join(args, " ")
			resp, err := asker.Ask(context.Background(), query)
			if err != nil {
				return fmt.Errorf("ask query failed: %w", err)
			}

			fmt.Fprintln(cmd.OutOrStdout(), resp)
			return nil
		},
	}

	return cmd
}
