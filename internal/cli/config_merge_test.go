package cli

import (
	"testing"

	"github.com/spf13/cobra"
)

// The config code verb and the project-configuration command share a name;
// both must stay reachable through the one command.
func TestConfigVerbKeepsProjectConfigCommand(t *testing.T) {
	verb := &cobra.Command{Use: "config KEY", Args: cobra.ExactArgs(1), RunE: func(*cobra.Command, []string) error { return nil }}
	other := &cobra.Command{Use: "def"}
	cmds := mergeConfigVerb([]*cobra.Command{other, verb})
	var configs []*cobra.Command
	for _, c := range cmds {
		if c.Name() == "config" {
			configs = append(configs, c)
		}
	}
	if len(configs) != 1 {
		t.Fatalf("want one config command, got %d", len(configs))
	}
	c := configs[0]
	if err := c.Args(c, nil); err != nil {
		t.Errorf("config with no argument must show the project configuration: %v", err)
	}
	if err := c.Args(c, []string{"DATABASE_URL"}); err != nil {
		t.Errorf("config KEY must reach the verb: %v", err)
	}
	found := false
	for _, sub := range c.Commands() {
		if sub.Name() == "edit" {
			found = true
		}
	}
	if !found {
		t.Error("config edit is missing")
	}
	if got := mergeConfigVerb([]*cobra.Command{other}); len(got) != 2 || got[1].Name() != "config" {
		t.Errorf("without a config verb the project command must still be added, got %d commands", len(got))
	}
}
