package gitutil

import (
	"crypto/sha256"
	"fmt"
	"os"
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
	root, err := runGit(path, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	root, err = canonical(root)
	if err != nil {
		return nil, err
	}
	common, err := runGit(root, "rev-parse", "--git-common-dir")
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
	gd, err := runGit(root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	gd, err = canonical(gd)
	if err != nil {
		return nil, err
	}
	branch, err := GetCurrentBranch(root)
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
// Dirty scopes are isolated now; sparse masking arrives with p3-layers.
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
	scope := base
	reads := []string{}
	changed, deleted, err := GetWorkingTreeChanges(id.Root)
	if err != nil {
		return "", nil, err
	}
	if len(changed)+len(deleted) > 0 {
		scope = id.DirtyScope()
		reads = append(reads, scope)
	}
	reads = append(reads, base)
	def := DetectDefaultBranch(paths)
	if def != base {
		reads = append(reads, def)
	}
	return scope, reads, nil
}

// LiveWorktreeScopes uses NUL records, preserving spaces/newlines in roots.
func LiveWorktreeScopes(path string) (map[string]bool, error) {
	common, err := CommonGitDir(path)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(common))
	repositoryID := fmt.Sprintf("%x", sum[:12])
	out, err := runGitRaw(path, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, record := range strings.Split(out, "\x00\x00") {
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
			if field == "detached" {
				live[id.CommittedScope()] = true
			}
		}
	}
	return live, nil
}
