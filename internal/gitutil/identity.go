package gitutil

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Identity separates the checkout to read from the repository it belongs to.
// RepositoryID is a colon-free digest of the canonical common directory.
type Identity struct {
	Root, CommonDir, GitDir, RepositoryID, ViewID, Branch string
}

func canonical(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

// CommonGitDir also works before the first commit, when installing hooks.
func CommonGitDir(path string) (string, error) {
	common, err := runGit(path, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(path, common)
	}
	return canonical(common)
}

func ResolveIdentity(path string) (*Identity, error) {
	return ResolveIdentityContext(context.Background(), path)
}
func identityGit(ctx context.Context, path string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = path
	b, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(b), nil
}
func ResolveIdentityContext(ctx context.Context, path string) (*Identity, error) {
	// One probe avoids four process starts on every worktree query. Older
	// Git versions and paths containing newlines use the individual probes,
	// whose outputs do not need to be split into records.
	batched := map[string]string{}
	if raw, err := identityGit(ctx, path, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir", "--absolute-git-dir", "--abbrev-ref", "HEAD"); err == nil {
		parts := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
		if len(parts) == 4 && filepath.IsAbs(parts[0]) && filepath.IsAbs(parts[1]) && filepath.IsAbs(parts[2]) {
			batched["rev-parse --show-toplevel"] = parts[0]
			batched["rev-parse --git-common-dir"] = parts[1]
			batched["rev-parse --absolute-git-dir"] = parts[2]
			batched["rev-parse --abbrev-ref HEAD"] = parts[3]
		}
	}
	run := func(path string, args ...string) (string, error) {
		if value, ok := batched[strings.Join(args, " ")]; ok {
			return value, nil
		}
		b, e := identityGit(ctx, path, args...)
		return strings.TrimSpace(b), e
	}
	root, err := run(path, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	root, err = canonical(root)
	if err != nil {
		return nil, err
	}
	common, err := run(root, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(root, common)
	}
	common, err = canonical(common)
	if err != nil {
		return nil, err
	}
	gd, err := run(root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	gd, err = canonical(gd)
	if err != nil {
		return nil, err
	}
	branch, err := run(root, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(branch, "@") || strings.ContainsAny(branch, ":\x00") {
		return nil, fmt.Errorf("branch %q uses reserved scope syntax", branch)
	}
	sum := sha256.Sum256([]byte(common))
	view := "root"
	if gd != common {
		view = filepath.Base(gd)
	}
	if strings.ContainsAny(view, ":\x00") {
		return nil, fmt.Errorf("worktree admin name %q cannot be a scope component", view)
	}
	return &Identity{Root: root, CommonDir: common, GitDir: gd, RepositoryID: fmt.Sprintf("%x", sum[:12]), ViewID: view, Branch: branch}, nil
}
func (i *Identity) CommittedScope() string {
	if i.Branch == "HEAD" {
		return "@d/" + i.RepositoryID + "/" + i.ViewID
	}
	return i.Branch
}
func (i *Identity) DirtyScope() string { return "@w/" + i.RepositoryID + "/" + i.ViewID }

// MainWorktreeRoot maps a linked checkout back to the original checkout's
// graph path prefix, including repositories with a separate git directory.
func MainWorktreeRoot(path string) (string, error) {
	out, err := runGitRaw(path, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	for _, field := range strings.Split(out, "\x00") {
		if strings.HasPrefix(field, "worktree ") {
			return canonical(strings.TrimPrefix(field, "worktree "))
		}
	}
	return "", fmt.Errorf("no main worktree found")
}

// ResolveReadBranches is the checked entry point used by database opens.
// This supplies committed scopes. The graph read adapter prepends the
// checkout's published dirty manifest inside the request snapshot.
func ResolveReadBranches(paths []string) (string, []string, error) {
	if len(paths) == 0 {
		return "default", []string{"default", "main"}, nil
	}
	if _, err := runGit(paths[0], "rev-parse", "--show-toplevel"); err != nil {
		return "default", []string{"default", "main"}, nil
	}
	id, err := ResolveIdentity(paths[0])
	if err != nil {
		return "", nil, err
	}
	base := id.CommittedScope()
	reads := []string{base}
	def, _, err := ResolveDefaultBranch(paths[0])
	if err != nil {
		return "", nil, err
	}
	if def != base {
		reads = append(reads, def)
	}
	return base, reads, nil
}

// LiveWorktreeScopes uses NUL records, preserving spaces/newlines in roots.
func LiveWorktreeScopes(path string) (map[string]bool, error) {
	return LiveWorktreeScopesContext(context.Background(), path)
}
func LiveWorktreeScopesContext(ctx context.Context, path string) (map[string]bool, error) {
	common, err := identityGit(ctx, path, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	common = strings.TrimSpace(common)
	if !filepath.IsAbs(common) {
		common = filepath.Join(path, common)
	}
	common, err = canonical(common)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(common))
	repositoryID := fmt.Sprintf("%x", sum[:12])
	out, err := identityGit(ctx, path, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, record := range strings.Split(out, "\x00\x00") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fields := strings.Split(record, "\x00")
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "worktree ") {
			continue
		}
		root := strings.TrimPrefix(fields[0], "worktree ")
		if _, err := os.Stat(root); os.IsNotExist(err) {
			continue
		}
		gd := filepath.Join(root, ".git")
		info, err := os.Stat(gd)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			data, err := os.ReadFile(gd)
			if err != nil {
				return nil, err
			}
			value, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
			if !ok {
				return nil, fmt.Errorf("invalid gitfile in %s", root)
			}
			gd = value
			if !filepath.IsAbs(gd) {
				gd = filepath.Join(root, gd)
			}
		}
		gd, err = canonical(gd)
		if err != nil {
			return nil, err
		}
		view := "root"
		if gd != common {
			view = filepath.Base(gd)
		}
		id := Identity{RepositoryID: repositoryID, ViewID: view, Branch: "HEAD"}
		live[id.DirtyScope()] = true
		for _, field := range fields {
			if branch, ok := strings.CutPrefix(field, "branch refs/heads/"); ok {
				live[branch] = true
			}
			if field == "detached" {
				live[id.CommittedScope()] = true
			}
		}
	}
	return live, nil
}
