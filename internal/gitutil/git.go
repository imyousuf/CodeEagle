// Package gitutil provides git-aware operations for branch tracking and diff analysis.
package gitutil

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// BranchInfo holds information about the current git branch state.
type BranchInfo struct {
	CurrentBranch   string
	DefaultBranch   string // logical scope name, not necessarily a local ref
	IsFeatureBranch bool   // true if current != default
	Ahead           int    // commits ahead of default
	Behind          int    // commits behind default
}

// ChangedFile represents a file changed between branches.
type ChangedFile struct {
	Path      string
	Status    string // "added", "modified", "deleted", "renamed"
	Additions int
	Deletions int
}

// BranchDiff contains branch info plus the list of changed files.
type BranchDiff struct {
	BranchInfo
	ChangedFiles []ChangedFile
}

// CommitInfo holds metadata for a single git commit.
type CommitInfo struct {
	Hash    string
	Author  string
	Date    string
	Message string
}

// GetBranchInfo returns information about the current branch relative to the default branch.
func GetBranchInfo(repoPath string) (*BranchInfo, error) {
	current, err := runGit(repoPath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("get current branch: %w", err)
	}

	defaultBranch, defaultRef, err := ResolveDefaultBranch(repoPath)
	if err != nil {
		return nil, fmt.Errorf("detect default branch: %w", err)
	}

	info := &BranchInfo{
		CurrentBranch:   current,
		DefaultBranch:   defaultBranch,
		IsFeatureBranch: current != defaultBranch,
	}

	if info.IsFeatureBranch {
		ahead, behind, err := getAheadBehind(repoPath, defaultRef, current)
		if err == nil {
			info.Ahead = ahead
			info.Behind = behind
		}
	}

	return info, nil
}

// GetBranchDiff returns the branch info plus all files changed compared to the default branch.
func GetBranchDiff(repoPath string) (*BranchDiff, error) {
	info, err := GetBranchInfo(repoPath)
	if err != nil {
		return nil, err
	}

	diff := &BranchDiff{BranchInfo: *info}

	if !info.IsFeatureBranch {
		return diff, nil
	}

	// Get changed files with stats using diff against the merge-base.
	_, defaultRef, err := ResolveDefaultBranch(repoPath)
	if err != nil {
		return diff, err
	}
	mergeBase, err := runGit(repoPath, "merge-base", defaultRef, "HEAD")
	if err != nil {
		return diff, nil // return what we have without file details
	}

	numstatOutput, err := runGit(repoPath, "diff", "--numstat", mergeBase+"..HEAD")
	if err != nil {
		return diff, nil
	}

	nameStatusOutput, err := runGit(repoPath, "diff", "--name-status", mergeBase+"..HEAD")
	if err != nil {
		return diff, nil
	}

	// Parse name-status to get file status.
	statusMap := parseNameStatus(nameStatusOutput)

	// Parse numstat for additions/deletions.
	for _, line := range strings.Split(numstatOutput, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 3 {
			continue
		}
		adds, _ := strconv.Atoi(parts[0])
		dels, _ := strconv.Atoi(parts[1])
		path := parts[2]

		status := "modified"
		if s, ok := statusMap[path]; ok {
			status = s
		}

		diff.ChangedFiles = append(diff.ChangedFiles, ChangedFile{
			Path:      path,
			Status:    status,
			Additions: adds,
			Deletions: dels,
		})
	}

	return diff, nil
}

// GetFileHistory returns the most recent commits that touched the given file.
func GetFileHistory(repoPath, filePath string, limit int) ([]CommitInfo, error) {
	if limit <= 0 {
		limit = 10
	}
	output, err := runGit(repoPath, "log", fmt.Sprintf("-n%d", limit),
		"--format=%H|%an|%ai|%s", "--", filePath)
	if err != nil {
		return nil, fmt.Errorf("get file history for %s: %w", filePath, err)
	}
	return parseCommitLog(output), nil
}

// GetCommitsBetween returns the commits on the current branch that are not in baseBranch.
func GetCommitsBetween(repoPath, baseBranch string) ([]CommitInfo, error) {
	output, err := runGit(repoPath, "log", "--format=%H|%an|%ai|%s", baseBranch+"..HEAD")
	if err != nil {
		return nil, fmt.Errorf("get commits between %s and HEAD: %w", baseBranch, err)
	}
	return parseCommitLog(output), nil
}

// ResolveDefaultBranch separates the graph scope from the ref used to read
// committed content. A clone may have only a remote-tracking default branch.
func ResolveDefaultBranch(repoPath string) (name, ref string, err error) {
	valid := func(ref string) bool {
		_, err := runGit(repoPath, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
		return err == nil
	}
	for _, name := range []string{"main", "master"} {
		ref := "refs/heads/" + name
		if valid(ref) {
			return name, ref, nil
		}
	}
	if remote, e := runGit(repoPath, "symbolic-ref", "refs/remotes/origin/HEAD"); e == nil && strings.HasPrefix(remote, "refs/remotes/origin/") {
		name := strings.TrimPrefix(remote, "refs/remotes/origin/")
		for _, ref := range []string{"refs/heads/" + name, remote} {
			if valid(ref) {
				return name, ref, nil
			}
		}
	}
	if current, e := runGit(repoPath, "symbolic-ref", "--short", "HEAD"); e == nil && valid("refs/heads/"+current) {
		return current, "refs/heads/" + current, nil
	}
	return "", "", fmt.Errorf("no resolvable default branch in %q (tried local main, master, origin/HEAD and current branch)", repoPath)
}

func detectDefaultBranch(repoPath string) (string, error) {
	name, _, err := ResolveDefaultBranch(repoPath)
	return name, err
}

// getAheadBehind returns how many commits the current branch is ahead/behind relative to base.
func getAheadBehind(repoPath, base, current string) (ahead, behind int, err error) {
	output, err := runGit(repoPath, "rev-list", "--left-right", "--count", base+"..."+current)
	if err != nil {
		return 0, 0, err
	}
	parts := strings.Fields(output)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("unexpected rev-list output: %q", output)
	}
	behind, _ = strconv.Atoi(parts[0])
	ahead, _ = strconv.Atoi(parts[1])
	return ahead, behind, nil
}

// parseNameStatus parses "git diff --name-status" output into a map of path -> status.
func parseNameStatus(output string) map[string]string {
	result := make(map[string]string)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 2 {
			continue
		}
		statusCode := parts[0]
		path := parts[len(parts)-1] // use last field; for renames this is the new path

		switch {
		case strings.HasPrefix(statusCode, "A"):
			result[path] = "added"
		case strings.HasPrefix(statusCode, "D"):
			result[path] = "deleted"
		case strings.HasPrefix(statusCode, "R"):
			result[path] = "renamed"
		default:
			result[path] = "modified"
		}
	}
	return result
}

// parseCommitLog parses lines formatted as "hash|author|date|message".
func parseCommitLog(output string) []CommitInfo {
	var commits []CommitInfo
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) < 4 {
			continue
		}
		commits = append(commits, CommitInfo{
			Hash:    parts[0],
			Author:  parts[1],
			Date:    parts[2],
			Message: parts[3],
		})
	}
	return commits
}

// GetCurrentBranch returns the name of the current git branch (e.g., "main", "feature-x").
// Returns "HEAD" if in detached HEAD state.
func GetCurrentBranch(repoPath string) (string, error) {
	branch, err := runGit(repoPath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", fmt.Errorf("get current branch: %w", err)
	}
	return branch, nil
}

// ListLocalBranches returns all local branch names in the repository.
func ListLocalBranches(repoPath string) ([]string, error) {
	output, err := runGit(repoPath, "for-each-ref", "--format=%(refname:short)", "refs/heads/")
	if err != nil {
		return nil, fmt.Errorf("list local branches: %w", err)
	}
	if output == "" {
		return nil, nil
	}
	var branches []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			branches = append(branches, line)
		}
	}
	return branches, nil
}

// GetCurrentHEAD returns the full commit hash of HEAD for the given repository.
func GetCurrentHEAD(repoPath string) (string, error) {
	return runGit(repoPath, "rev-parse", "HEAD")
}

// GetChangedFilesSince returns the files that changed between sinceCommit and HEAD.
// Files are categorized as added, modified, or deleted.
func GetChangedFilesSince(repoPath, sinceCommit string) (added, modified, deleted []string, err error) {
	output, err := runGit(repoPath, "diff", "--name-status", sinceCommit+"..HEAD")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("git diff --name-status: %w", err)
	}

	statusMap := parseNameStatus(output)
	for path, status := range statusMap {
		switch status {
		case "added":
			added = append(added, path)
		case "deleted":
			deleted = append(deleted, path)
		default:
			// "modified", "renamed" treated as modified
			modified = append(modified, path)
		}
	}
	return added, modified, deleted, nil
}

// runGit executes a git command in the given repository path and returns trimmed stdout.
// runGitRaw returns git's output byte for byte.
//
// runGit trims surrounding whitespace, which is right for the commands that
// print a single value and wrong for any whose output has significant leading
// whitespace. `status --porcelain` is the latter: a record like " M file"
// begins with a space, and trimming it shifts every path in the first record
// by one character.
func runGitRaw(repoPath string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = repoPath
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(output), nil
}

func runGit(repoPath string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = repoPath
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(output)), nil
}
