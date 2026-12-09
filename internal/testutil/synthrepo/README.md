# Synthetic indexing fixtures

`synthrepo.Generate(ctx, emptyRoot, options)` creates a disposable Git repository
at `emptyRoot/main`. All linked worktrees live under `emptyRoot/worktrees`.
It runs Git only, with no CodeEagle invocation or model calls.

```go
if _, err := exec.LookPath("git"); err != nil {
    t.Skipf("git unavailable: %v", err)
}
repo, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{
    Seed: 42, Files: 120, Packages: 9, History: 4,
})
// Check err after each helper call.
branch, err := repo.Branch(ctx, "feature/example", synthrepo.Changes{
    Edits: 2, Adds: 1, Deletes: 1, Renames: 1,
})
attached, err := repo.Worktree(ctx, "attached", branch, false)
detached, err := repo.Worktree(ctx, "detached", branch, true)
err = repo.Dirty(ctx, detached, synthrepo.MixedChanges(5))
```

`Files` is the exact initial tracked-file count, including three root manifests
and a README per package. Packages rotate between Go, Python and TypeScript.
Each has an entry file calling a helper in another file; Python/TypeScript
import that helper, and Go also imports the standard library. Extra source files
call those helpers. Zero options select 60 files, three packages and three main
commits. Set at least three packages and `3 + 3*Packages` files.

`Changes.Size()` counts changed **paths**: edits + adds + deletes + twice renames.
This matches `git diff --no-renames --name-only main branch`; `-M` instead sees
exact-content renames. `MixedChanges(n)` yields exactly n paths and includes all
four operations for n >= 5. Edits append comments; additions introduce functions,
and deletes/renames can intentionally leave unresolved references. Branch variants
need not compile.

`Branch` requires a clean main checkout and returns it to main after committing.
Each branch starts from `repo.MainCommit`. `Dirty` leaves tracked changes unstaged
and new files untracked. Helpers are sequential; finish fixture construction
before running concurrent save benchmarks. Errors are returned without resetting
files; discard the fixture after a failed mutating helper.

`Options.Branches` and `Options.Worktrees` include main. `Detached` counts linked
worktrees with detached HEADs. Attached worktrees require distinct non-main
branches. `DiffSizes` cycles across generated branches. A fixed seed, options and
helper call sequence yield identical file contents, selected paths and commit
IDs, independent of temporary absolute paths, host Git config, identity and time.
File modification times are not pinned. Git hooks, signing and automatic garbage
collection are disabled for fixture commands. Caller-supplied Git environment
variables are isolated so they cannot redirect fixture operations to another repo.

`TargetScale(seed)` explicitly selects 36,000 files, 900 packages, 300 total
branches and 250 total checkouts (84 detached). Its branch diffs cycle through
eight 140-path diffs, one 1,800-path diff and one 2,800-path diff. This creates
millions of checked-out files and requires substantial disk/time; routine tests
never generate this preset. Callers own the empty root and its cleanup, typically
through `testing.T.TempDir` or `testing.B.TempDir`.
