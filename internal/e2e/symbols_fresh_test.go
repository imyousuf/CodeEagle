package e2e_test

import (
	"strings"
	"testing"
)

func TestSymbolFreshDirect(t *testing.T) {
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	for _, method := range []string{"find_symbol", "refs", "callers", "impls"} {
		name := "Latest_" + method
		write(t, f.repo.Dir, "fresh.go", "package view\nfunc "+name+"(){}\nfunc FreshCaller(){"+name+"()}\n")
		out := f.command(t, f.repo.Dir, method, "--fresh", name)
		if method != "impls" && !strings.Contains(out, map[bool]string{true: name, false: "FreshCaller"}[method == "find_symbol"]) {
			t.Fatalf("%s fresh: %s", method, out)
		}
	}
}
