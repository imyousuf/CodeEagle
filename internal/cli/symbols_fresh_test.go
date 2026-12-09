package cli

import "testing"

func TestSymbolCommandsAcceptFresh(t *testing.T) {
	for _, method := range []string{"find_symbol", "refs", "callers", "impls"} {
		cmd := newSymbolCmd(method)
		if err := cmd.ParseFlags([]string{"--fresh"}); err != nil {
			t.Errorf("%s: %v", method, err)
		}
	}
}
