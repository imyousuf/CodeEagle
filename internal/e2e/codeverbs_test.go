package e2e_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/cli/codeverbs"
)

func TestCodeVerbsBranchView(t *testing.T) {
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	git(t, f.repo.Dir, "branch", "codeverbs")
	branch, e := f.repo.Worktree(context.Background(), "codeverbs-view", "codeverbs", false)
	if e != nil {
		t.Fatal(e)
	}
	write(t, branch, "kept.go", "package view\n// ViewKept is the branch implementation.\nfunc ViewKept() int { return 42 }\nfunc BranchOnly() {}\n")
	write(t, branch, "kept_test.go", "package view\nfunc TestViewKept() { ViewKept() }\n")
	git(t, branch, "add", "-A")
	git(t, branch, "commit", "-qm", "branch code verb fixture")
	f.sync(t, branch)
	for _, tc := range []struct {
		verb, target, want string
		flags              []string
	}{
		{"def", "ViewKept", "return 42", []string{"--body"}},
		{"outline", "kept.go", "BranchOnly", nil},
		{"explain", "ViewKept", "TestViewKept", nil},
		{"pkg", "view", "view.BranchOnly", nil},
		{"tests", "ViewKept", "TestViewKept", nil},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			args := append([]string{tc.verb, tc.target, "--budget", "8000"}, tc.flags...)
			out := f.command(t, branch, args...)
			if !strings.Contains(out, tc.want) {
				t.Fatalf("branch: %s", out)
			}
			main := f.command(t, f.repo.Dir, args...)
			if strings.Contains(main, tc.want) {
				t.Fatalf("branch leaked into main: %s", main)
			}
			// Explicit branch selection reads the branch while cwd stays on main.
			selected := f.command(t, f.repo.Dir, append([]string{"--branch", "codeverbs"}, args...)...)
			if !strings.Contains(selected, tc.want) {
				t.Fatalf("selected branch: %s", selected)
			}
			raw := f.command(t, branch, tc.verb, tc.target, "--json")
			var result codeverbs.Result
			if e := json.Unmarshal([]byte(raw), &result); e != nil {
				t.Fatal(raw, e)
			}
			if result.Generation == 0 || len(result.Entries) != 1 {
				t.Fatalf("unstamped response: %+v", result)
			}
		})
	}
	out := f.command(t, branch, "query", "--type", "Package", "--package", "view")
	if !strings.Contains(out, "1 result(s)") {
		t.Fatal(out)
	}
}
