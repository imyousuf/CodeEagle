package cli

import "testing"

func TestLayerBranchRejectsReservedScopes(t *testing.T) {
	for _, name := range []string{"@w/repo/root", "@d/repo/root", "@meetings", "bad:name", "bad\x00name"} {
		if err := validateLayerBranch(name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, name := range []string{"", "main", "feature/topic"} {
		if err := validateLayerBranch(name); err != nil {
			t.Errorf("rejected %q: %v", name, err)
		}
	}
}
