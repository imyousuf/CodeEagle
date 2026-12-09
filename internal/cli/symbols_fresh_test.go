package cli

import "testing"

func TestSymbolCommandsAcceptFresh(t *testing.T) {
	for _, method := range []string{"find_symbol", "refs", "callers", "impls"} {
		cmd := newSymbolCmd(method)
		if err := cmd.ParseFlags([]string{"--fresh", "--json", "--tests", "--ids", "--budget", "100", "--limit", "5"}); err != nil {
			t.Errorf("%s: %v", method, err)
		}
		for _, name := range []string{"json", "tests", "ids", "budget", "limit", "fresh"} {
			if cmd.Flags().Lookup(name) == nil {
				t.Errorf("%s missing --%s", method, name)
			}
		}
		if cmd.Flags().Lookup("json").DefValue != "false" {
			t.Errorf("%s --json default = %s", method, cmd.Flags().Lookup("json").DefValue)
		}
	}
}
