// Package synthrepo builds disposable deterministic Git repositories for index
// benchmarks and view-correctness tests. It never invokes CodeEagle or a model.
package synthrepo

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Options controls the fixture. Zero values select 60 tracked files, three
// packages (one per language), three commits, main only. Branches and Worktrees
// count main itself. Files includes the three root manifests and package READMEs.
type Options struct {
	Seed                          int64
	Files, Packages, History      int
	Branches, Worktrees, Detached int
	// DiffSizes cycles through changed-path counts for generated branches.
	// A rename counts as TWO paths (git diff --no-renames --name-only).
	DiffSizes []int
	// DefaultBranch covers clones and repositories without local main/master.
	DefaultBranch string
	// NonCodeFiles adds documents sharing a directory hierarchy, in addition
	// to Files source/manifest paths.
	NonCodeFiles int
}

// TargetScale is an opt-in, disk-intensive benchmark shape. It creates 249
// linked worktrees in addition to main, of which 84 have detached HEADs.
func TargetScale(seed int64) Options {
	return Options{Seed: seed, Files: 36000, Packages: 900, History: 5,
		Branches: 300, Worktrees: 250, Detached: 84,
		DiffSizes: []int{140, 140, 140, 140, 140, 140, 140, 140, 1800, 2800}}
}

// Changes describes disjoint edits to tracked source files, additions,
// deletions and exact-content renames. Counts must be non-negative.
type Changes struct{ Edits, Adds, Deletes, Renames int }

// Size counts affected paths, including both sides of a rename.
func (c Changes) Size() int { return c.Edits + c.Adds + c.Deletes + 2*c.Renames }

func (c Changes) validate(available int) error {
	if c.Edits < 0 || c.Adds < 0 || c.Deletes < 0 || c.Renames < 0 {
		return fmt.Errorf("change counts must be non-negative")
	}
	if c.Edits > available || c.Deletes > available-c.Edits || c.Renames > available-c.Edits-c.Deletes {
		return fmt.Errorf("changes require more than %d available source files", available)
	}
	return nil
}

// MixedChanges produces exactly size changed paths, including every operation
// kind when size >= 5. Smaller diffs use edits. Negative sizes are invalid.
func MixedChanges(size int) Changes {
	n := size / 5
	return Changes{Edits: n + size%5, Adds: n, Deletes: n, Renames: n}
}

// Repo describes the fixture. Dir is the main checkout; all data lives under
// Root. Branches/Worktrees include main first. Helpers are sequential, intended
// for a single fixture-owning test goroutine.
type Repo struct {
	Root, Dir, MainCommit string
	DefaultBranch         string
	Branches, Worktrees   []string
	Sources               []string // main's tracked source paths, relative to Dir
	seed                  int64
	serial, commits       int
}

func normalize(o Options) (Options, error) {
	if o.DefaultBranch == "" {
		o.DefaultBranch = "main"
	}
	if o.NonCodeFiles < 0 {
		return o, fmt.Errorf("negative non-code file count")
	}
	if o.Files == 0 {
		o.Files = 60
	}
	if o.Packages == 0 {
		o.Packages = 3
	}
	if o.History == 0 {
		o.History = 3
	}
	if o.Branches == 0 {
		o.Branches = 1
	}
	if o.Worktrees == 0 {
		o.Worktrees = 1
	}
	if o.Packages < 3 || o.Files < 3+3*o.Packages || o.History < 1 || o.Branches < 1 || o.Worktrees < 1 || o.Detached < 0 || o.Detached >= o.Worktrees {
		return o, fmt.Errorf("invalid shape: need >=3 packages, >=3 files/package plus 3 manifests, positive history/branches/worktrees, and detached < worktrees")
	}
	if o.Worktrees-1-o.Detached > o.Branches-1 {
		return o, fmt.Errorf("attached worktrees need distinct non-main branches")
	}
	if len(o.DiffSizes) == 0 {
		o.DiffSizes = []int{5}
	}
	for _, size := range o.DiffSizes {
		if size < 0 {
			return o, fmt.Errorf("negative diff size")
		}
		if err := MixedChanges(size).validate(o.Files - 3 - o.Packages); err != nil {
			return o, err
		}
	}
	return o, nil
}

// Generate creates a fixture in an empty directory. The main checkout stays
// clean on main. Git identity/config and commit times are isolated from the
// host, so equal options/helper calls yield equal commit IDs. Tests should skip
// if exec.LookPath("git") fails; other errors are real failures.
func Generate(ctx context.Context, root string, options Options) (*Repo, error) {
	o, err := normalize(options)
	if err != nil {
		return nil, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	if len(entries) != 0 {
		return nil, fmt.Errorf("fixture root must be empty: %s", root)
	}
	r := &Repo{Root: root, Dir: filepath.Join(root, "main"), DefaultBranch: o.DefaultBranch, seed: o.Seed}
	if err := os.Mkdir(r.Dir, 0o755); err != nil {
		return nil, err
	}
	if _, err := r.git(ctx, r.Dir, "init", "-q", "--template=", "-b", r.DefaultBranch); err != nil {
		return nil, err
	}
	for path, content := range map[string]string{
		"go.mod":         "module example.com/synth\n\ngo 1.23\n",
		"package.json":   "{\"name\":\"synth\",\"private\":true,\"type\":\"module\"}\n",
		"pyproject.toml": "[project]\nname = \"synth\"\nversion = \"0.0.0\"\n",
	} {
		if err := write(r.Dir, path, content); err != nil {
			return nil, err
		}
	}
	rng := rand.New(rand.NewSource(o.Seed))
	for i := 0; i < o.Packages; i++ {
		dir := fmt.Sprintf("packages/p%03d", i)
		ext := []string{"go", "py", "ts"}[i%3]
		if err := write(r.Dir, dir+"/README.md", fmt.Sprintf("# Package p%03d\n\nEntry calls the [helper](helper.%s) in another file. Seed %d.\n", i, ext, o.Seed)); err != nil {
			return nil, err
		}
		for _, name := range []string{"entry", "helper"} {
			path := dir + "/" + name + "." + ext
			if err := write(r.Dir, path, source(ext, name, i, rng.Int63())); err != nil {
				return nil, err
			}
			r.Sources = append(r.Sources, path)
		}
	}
	for i := 3 + 3*o.Packages; i < o.Files; i++ {
		pkg := (i - 3 - 3*o.Packages) % o.Packages
		ext := []string{"go", "py", "ts"}[pkg%3]
		name := fmt.Sprintf("extra_%06d", i)
		path := fmt.Sprintf("packages/p%03d/%s.%s", pkg, name, ext)
		if err := write(r.Dir, path, source(ext, name, pkg, rng.Int63())); err != nil {
			return nil, err
		}
		r.Sources = append(r.Sources, path)
	}
	for i := 0; i < o.NonCodeFiles; i++ {
		if err := write(r.Dir, fmt.Sprintf("documents/shared/note%03d.txt", i), fmt.Sprintf("Shared directory document %d.\n", i)); err != nil {
			return nil, err
		}
	}
	if err := r.commit(ctx, "initial packages"); err != nil {
		return nil, err
	}
	for i := 1; i < o.History; i++ {
		if err := appendComment(r.Dir, r.Sources[(i-1)%len(r.Sources)], fmt.Sprintf("history %d seed %d", i, o.Seed)); err != nil {
			return nil, err
		}
		if err := r.commit(ctx, fmt.Sprintf("history %d", i)); err != nil {
			return nil, err
		}
	}
	head, err := r.git(ctx, r.Dir, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	r.MainCommit = strings.TrimSpace(head)
	r.Branches, r.Worktrees = []string{r.DefaultBranch}, []string{r.Dir}
	for i := 1; i < o.Branches; i++ {
		if _, err := r.Branch(ctx, fmt.Sprintf("synth/b%03d", i), MixedChanges(o.DiffSizes[(i-1)%len(o.DiffSizes)])); err != nil {
			return nil, err
		}
	}
	for i := 1; i < o.Worktrees; i++ {
		detached := i > o.Worktrees-1-o.Detached
		ref := r.Branches[i%len(r.Branches)]
		if _, err := r.Worktree(ctx, fmt.Sprintf("w%03d", i), ref, detached); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func source(ext, name string, pkg int, value int64) string {
	switch ext {
	case "go":
		if name == "helper" {
			return fmt.Sprintf("package p%03d\n\nfunc Helper() int64 { return %d }\n", pkg, value)
		}
		return fmt.Sprintf("package p%03d\n\nimport \"fmt\"\n\nfunc F_%s() string { return fmt.Sprint(Helper(), %d) }\n", pkg, name, value)
	case "py":
		if name == "helper" {
			return fmt.Sprintf("def helper():\n    return %d\n", value)
		}
		return fmt.Sprintf("from .helper import helper\n\ndef f_%s():\n    return helper() + %d\n", name, value)
	default:
		if name == "helper" {
			return fmt.Sprintf("export function helper(): number { return %d; }\n", value%1000000)
		}
		return fmt.Sprintf("import { helper } from './helper';\n\nexport function f_%s(): number { return helper() + %d; }\n", name, value%1000000)
	}
}

func write(dir, path, content string) error {
	full := filepath.Join(dir, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(content), 0o644)
}

func appendComment(dir, path, text string) error {
	content, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
	if err != nil {
		return err
	}
	prefix := "//"
	if strings.HasSuffix(path, ".py") {
		prefix = "#"
	}
	return write(dir, path, string(content)+prefix+" "+text+"\n")
}

// Branch commits a diff from MainCommit and returns to main. Call it with main
// clean and checked out. Helpers never force-reset a tree; discard a fixture
// after a failed mutation if it has partially applied changes.
func (r *Repo) Branch(ctx context.Context, name string, changes Changes) (branch string, err error) {
	if strings.Contains(name, ":") {
		return "", fmt.Errorf("branch name must be colon-free")
	}
	if _, err := r.git(ctx, r.Dir, "check-ref-format", "--branch", name); err != nil {
		return "", err
	}
	if err := changes.validate(len(r.Sources)); err != nil {
		return "", err
	}
	status, err := r.git(ctx, r.Dir, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	head, err := r.git(ctx, r.Dir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", err
	}
	if status != "" || strings.TrimSpace(head) != r.DefaultBranch {
		return "", fmt.Errorf("branch creation requires clean main checkout")
	}
	if _, err := r.git(ctx, r.Dir, "checkout", "-q", "-b", name, r.MainCommit); err != nil {
		return "", err
	}
	defer func() {
		_, restoreErr := r.git(ctx, r.Dir, "checkout", "-q", r.DefaultBranch)
		err = errors.Join(err, restoreErr)
	}()
	if err := r.apply(r.Dir, changes); err != nil {
		return "", err
	}
	if err := r.commit(ctx, "branch "+name); err != nil {
		return "", err
	}
	r.Branches = append(r.Branches, name)
	return name, nil
}

// Worktree creates a linked checkout under Root/worktrees. name must be one
// path component. Attached worktrees need an unoccupied branch; detached ones
// can share any existing branch/commit.
func (r *Repo) Worktree(ctx context.Context, name, ref string, detached bool) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("invalid worktree name")
	}
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("invalid worktree ref")
	}
	path := filepath.Join(r.Root, "worktrees", name)
	args := []string{"worktree", "add", "-q"}
	if detached {
		args = append(args, "--detach")
	}
	args = append(args, "--", path, ref)
	if _, err := r.git(ctx, r.Dir, args...); err != nil {
		return "", err
	}
	r.Worktrees = append(r.Worktrees, path)
	return path, nil
}

// Dirty applies unstaged edits/deletions and untracked additions/rename targets
// to main or one of this fixture's linked worktrees.
func (r *Repo) Dirty(ctx context.Context, dir string, changes Changes) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, known := range r.Worktrees {
		if dir == known {
			return r.apply(dir, changes)
		}
	}
	return fmt.Errorf("not a fixture worktree: %s", dir)
}

func (r *Repo) apply(dir string, changes Changes) error {
	var candidates []string
	for _, path := range r.Sources {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(path))); err == nil {
			candidates = append(candidates, path)
		}
	}
	if err := changes.validate(len(candidates)); err != nil {
		return err
	}
	r.serial++
	rng := rand.New(rand.NewSource(r.seed + int64(r.serial)))
	rng.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })
	n := 0
	for i := 0; i < changes.Edits; i++ {
		if err := appendComment(dir, candidates[n], fmt.Sprintf("edit %d seed %d", r.serial, r.seed)); err != nil {
			return err
		}
		n++
	}
	for i := 0; i < changes.Deletes; i++ {
		if err := os.Remove(filepath.Join(dir, candidates[n])); err != nil {
			return err
		}
		n++
	}
	for i := 0; i < changes.Renames; i++ {
		path := candidates[n]
		to := filepath.Join(filepath.Dir(path), fmt.Sprintf("renamed_%d_%s", r.serial, filepath.Base(path)))
		if err := os.Rename(filepath.Join(dir, path), filepath.Join(dir, to)); err != nil {
			return err
		}
		n++
	}
	for i := 0; i < changes.Adds; i++ {
		name := fmt.Sprintf("added_%d_%d", r.serial, i)
		if err := write(dir, "packages/p000/"+name+".go", source("go", name, 0, rng.Int63())); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) commit(ctx context.Context, message string) error {
	if _, err := r.git(ctx, r.Dir, "add", "-A"); err != nil {
		return err
	}
	if _, err := r.git(ctx, r.Dir, "commit", "-q", "--allow-empty", "-m", message); err != nil {
		return err
	}
	r.commits++
	return nil
}

func (r *Repo) git(ctx context.Context, dir string, args ...string) (string, error) {
	flags := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "commit.gpgsign=false", "-c", "core.autocrlf=false", "-c", "gc.auto=0"}
	cmd := exec.CommandContext(ctx, "git", append(flags, args...)...)
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	date := time.Unix(1700000000+int64(r.commits), 0).UTC().Format(time.RFC3339)
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=Synth", "GIT_AUTHOR_EMAIL=synth@example.invalid",
		"GIT_COMMITTER_NAME=Synth", "GIT_COMMITTER_EMAIL=synth@example.invalid", "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %v: %w: %s", args, err, out)
	}
	return string(out), nil
}
