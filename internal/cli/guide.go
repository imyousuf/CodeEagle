package cli

import (
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/mcp"
	"github.com/spf13/cobra"
	"strings"
)

func newGuideCmd() *cobra.Command {
	return &cobra.Command{Use: "guide", Short: "Print CodeEagle guidance for project CLAUDE.md", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "## Code discovery with CodeEagle\n\n"+strings.ReplaceAll(mcp.CodeInstructions, ". ", ".\n")+"\n\nCLI: codeeagle <verb> <target>; MCP: use the named tool and its schema.\nMCP defaults to code mode; --tools verbs selects documents, --tools all adds legacy tools.")
		return err
	}}
}
