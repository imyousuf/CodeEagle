# Keeping every project indexed automatically

CodeEagle indexes a project when you run `codeeagle sync`. On a machine with
several projects that means remembering to run it, in the right directory,
for each one. The **worker** does it for you: it watches every project
registered on the machine and re-syncs whichever one's files changed.

It runs on **Linux** and **macOS**, and can install itself to start when you
log in.

---

## Contents

1. [What it does](#1-what-it-does)
2. [Registering more than one project](#2-registering-more-than-one-project)
3. [What actually gets watched](#3-what-actually-gets-watched)
4. [Running it](#4-running-it)
5. [Running it at login](#5-running-it-at-login-linux-and-macos)
6. [What triggers a sync](#6-what-triggers-a-sync)
7. [Tuning it](#7-tuning-it)
8. [Watching what it does](#8-watching-what-it-does)
9. [Troubleshooting](#9-troubleshooting)

---

## 1. What it does

```bash
codeeagle worker
```

It reads the list of projects registered on this machine, watches the
directories each of them indexes, and when one project's files have been quiet
for a moment, runs that project's sync — from that project's directory, with
that project's configuration.

Sync runs in-process with the project's explicit configuration and root.
The worker owns its graph and available vector handles until shutdown, and
serves CLI and MCP reads over a Unix socket. Jobs recover parser panics as
errors so other projects remain watched. A second worker naming an already
owned database is refused, including when it uses a different configuration
directory. Stop the existing owner before starting another one.

Query, rag, status, sync, agent commands and find/brief/show use the owner
when it is running. Without an owner they acquire its database lock for their
direct operation. MCP graph tools acquire a direct handle for one operation
when the worker is absent. Multi-step snapshot consistency and generation
waits will be provided by the snapshot phase; this transport does not yet
promise them.

When `transcripts.jev_api_key` is set, each sync also relates what changed to
the meetings that discussed it and refreshes those briefs, one bounded batch
per sync (`docs/artifact-relations.md`, "Pipeline and bounds"). Nothing in the
worker changes for it, and a failure there never fails the sync. A project
with a large backlog of documents and meetings works through it over many
syncs; `codeeagle relations` gets through it in one.

---

## 2. Registering more than one project

### Database ownership protocol

The daemon transport identifies a database by its canonical filesystem path,
including symlink resolution. Ownership uses an exclusive `flock` on
`<database>/daemon.lock`; two configuration directories naming the same
database cannot create two owners. The lock file stays on disk after shutdown.
Its presence does not mean a worker is running: the kernel lock is authoritative.

The owner publishes `<ConfigDir>/codeeagle.sock` with mode `0600`. An endpoint
record at `<database>/daemon.json` lets clients using another configuration
directory find that socket. Stale sockets are removed only while the database
lock is held. A live socket is never replaced. Shutdown stops requests and
drains handlers, closes database handles, then releases the ownership lock.

The wire format is one JSON request and response per Unix connection, with
protocol version `1`. Requests carry an operation, repository identity, view
root, optional paths, and an operation-specific payload. Responses carry a
view, graph generation, requested/completed job revisions, pending-embedding
count, per-file errors (count, paths and diagnostics), background failure count,
last background error, next retry time, payload, and any whole-job error. Every daemon read request uses one Badger read
transaction; its graph reads and generation stamp come from that snapshot.
A generation advances in the same transaction as a graph publication and
includes changes in the view's fallback scopes.

This is **not whole-sync atomicity**: a reader can see a sync partway through,
file by file. Ordinary files publish atomically; a file larger than one Badger
transaction publishes several atomic chunks, each with its own generation.
`--fresh` and `wait` complete only once the whole requested code job succeeds.
They do not wait for embeddings or models. The RPC `wait` request takes the
job's `revision`, which is distinct from the graph generation.

Use `query --fresh`, `rag --fresh`, or `find --fresh` to schedule an incremental
code sync for the caller's view, wait for its job revision, and then take the
response snapshot. That sync's Git status/diff discovers dirty, untracked and
deleted paths at the caller's root, including detached worktrees; there is no
separate, discarded status probe. Per-file parse failures complete the job with
diagnostics while successful files remain queryable; the retry ledger retries
failed paths on the next sync. Whole-job failures (such as Git, store or linker
errors) still fail the request. Standalone sync continues to warn on linker
errors, while the daemon code lane reports them as job failures.

Per-view queues coalesce saves for 300 ms and retain up to 4096 view records.
Code jobs and background work have separate workers. Superseding saves cancel
that view's running background work. Embedding reconciliation, global links,
document models, service summaries, LLM linking and relations run in the
background lane. The pending count records queued embeddable-node checks;
cache hits can finish without making an embedding call. A zero count alone
does not promise a fully embedded repository.

Unfinished background work accumulates the union of changed paths and retains
any Full request. Incremental vector work queries only those paths, without a
gaps or staleness scan. Full vector initialization, format migration, repository
backfill and stale-vector cleanup run only for explicit `sync --full` jobs;
there is no periodic full sweep. Search filters vectors whose graph nodes were
deleted until that cleanup. A backfill limit leaves pending checks for the next
code job (or a Full job), and is not a background failure.

Background failures retry per view with exponential backoff from 1 second to
10 minutes. The failure count, last error and retry deadline persist across
restart and appear in responses and `status`. Success resets the backoff;
supersession cancellation does not count as a provider failure. New saves do
not bypass an outstanding retry delay.

Requested/completed revisions and background intent are persisted in the
graph database under NUL-separated keys. Pending work is replayed after a
restart; execution is at least once. Standalone sync retains its synchronous
maintenance behavior when there is no worker.

Clients first try the registered daemon. Direct readers acquire a shared
lock on `daemon.lock`, so parallel queries can coexist; direct writers and
the daemon require an exclusive lock. When neither a live socket nor the lock
is available, clients retry for up to three seconds (or the caller's earlier
deadline) before reporting the unavailable owner. The MCP graph
adapter holds a direct fallback handle for one operation. Public verbs use
independent request state instead of a shared mutex; previously loaded briefs
can still be shown while a direct writer is busy.

The worker's list of projects is the registry at **`~/.codeeagle.conf`**. This
is the file that makes multi-project work possible, and it is worth
understanding.

`codeeagle init` adds an entry each time you set a project up:

```bash
cd ~/projects/my-service && codeeagle init
cd ~/projects/other-service && codeeagle init
cd ~ && codeeagle init          # a "project" can be your home directory
```

The result:

```yaml
projects:
    - name: my-service
      root: /home/you/projects/my-service
      config_dir: /home/you/projects/my-service/.CodeEagle
    - name: other-service
      root: /home/you/projects/other-service
      config_dir: /home/you/projects/other-service/.CodeEagle
    - name: you
      root: /home/you
      config_dir: /home/you/.CodeEagle
```

Three fields per project:

| Field | Meaning |
|---|---|
| `name` | What you call it. Used by `--project` and in the logs. |
| `root` | The directory a sync runs **from**. |
| `config_dir` | That project's `.CodeEagle`, holding its `config.yaml` and its graph. |

**Each project keeps its own graph.** They are separate databases under each
`config_dir`. A project is not aware of the others unless you ask for it with
`federate:` in its config.

**Only registered projects are watched.** The worker does not scan your disk
looking for `.CodeEagle` directories. If a project is missing from the worker,
it is missing from the registry — run `codeeagle init` in it.

To see what the worker makes of the registry:

```bash
codeeagle worker --list
```

```
PROJECT              ROOT                          WATCHES
-------              ----                          -------
my-service           /home/you/projects/my-service  /home/you/projects/my-service
other-service        /home/you/projects/other       /home/you/projects/other
you                  /home/you                      /home/you/Documents
                                                    /home/you/Downloads

3 project(s), 4 director(ies) after removing nested duplicates.
```

Anything unusable is reported rather than silently dropped:

```
Skipping old-project: read /home/you/gone/.CodeEagle/config.yaml: no such file or directory
```

---

## 3. What actually gets watched

**Not the project root — the directories that project's `config.yaml` lists
under `repositories:`.**

That distinction is the whole reason multiple projects work on one machine.
A root may contain far more than the project indexes. A home-directory project
looks like this:

```yaml
# ~/.CodeEagle/config.yaml
repositories:
  - path: /home/you/Documents
  - path: /home/you/Pictures
```

Its `root` is `/home/you`, which *contains* `~/projects/my-service`. If the
worker watched roots, every edit in `my-service` would look like a change to
your home project, and the same file would be indexed into two graphs. Watching
`repositories:` avoids that entirely.

**Where trees genuinely do overlap**, a change is attributed to the **most
specific** project that indexes it. If project A indexes `/code` and project B
indexes `/code/lib`, then editing `/code/lib/x.go` syncs B, not A.

**Some paths never trigger a sync**, whatever the configuration says:

- `.CodeEagle/` — where sync writes its own databases. Without this, finishing
  one sync would start the next, forever.
- `.git/` — churns on every checkout and is not indexed anyway.
- Anything matching that project's `watch.exclude`, and anything in its
  `.gitignore`.

Excludes are per project, so one project's patterns never suppress another's:

```yaml
watch:
  exclude:
    - "**/node_modules/**"
    - "**/dist/**"
    - "**/.claude/**"
```

This is worth setting. An excluded directory is never even given a filesystem
watch, so a large `node_modules` costs nothing rather than thousands of
watches.

### Only directories in use hold a watch

The operating system watches directories, not files: one watch per directory
reports changes to everything in it. Watching every directory of a large tree
for as long as the worker runs holds thousands of watches, almost all on
directories nothing has touched in months: photo albums, one folder per past
meeting recording. On macOS each watch is also an open file.

So the worker watches only what is in use:

- A directory whose contents changed within the **hot window** (14 days by
  default) is watched, and a change there is seen at once.
- Every other directory is **scanned** every 10 minutes, which costs one
  `stat` per entry and nothing in between. A scan that finds a change syncs
  the project and starts watching that directory again.
- A watched directory that stays quiet for the whole window is released back
  to scanning.
- The directories listed in `repositories:` are always watched, so a new
  folder directly under one, such as a new meeting recording, is seen at once.
- Watches across all projects stay within a **budget**, by default a quarter
  of the system's limit (`fs.inotify.max_user_watches` on Linux). When it is
  full, the directories changed longest ago are scanned instead, and the log
  says so once.

`codeeagle worker --list` shows, per project, how many directories would be
watched and how many scanned. `--watch-all` restores watching everything.

---

## 4. Running it

```bash
codeeagle worker --list     # what would be watched; changes nothing
codeeagle worker --once     # sync every project once, then exit
codeeagle worker            # watch, and sync on change
codeeagle worker --project my-service    # just one project
```

`codeeagle worker` runs in the foreground until you interrupt it. A sync
already in flight is allowed to finish rather than being killed halfway.

---

## 5. Running it at login (Linux and macOS)

```bash
codeeagle service install
codeeagle service status
codeeagle service uninstall
```

| Platform | Mechanism | Where it lives |
|---|---|---|
| **Linux** | systemd **user** unit | `~/.config/systemd/user/codeeagle-worker.service` |
| **macOS** | launchd **LaunchAgent** | `~/Library/LaunchAgents/com.github.imyousuf.codeeagle.worker.plist` |

Neither needs root. Neither runs for anyone else on the machine.

Preview before committing to it:

```bash
codeeagle service install --dry-run
```

### Why at login, and not at boot

Syncs read credentials out of your login keyring — config values written as
`$(keyring get baseten.co you@example.com)`. A service started before anyone
logs in has no unlocked keyring to read, and CodeEagle stops rather than carry
on with an empty credential. A boot-time service would therefore fail on its
first sync, reporting a credential-command error rather than the real problem.

Binding the worker to the login session removes that. The cost is that it does
not run while you are logged out, which is the right trade on a machine you
use.

### It runs with the PATH you installed it from

A service does not get your shell's `PATH`. systemd gives a user unit the
service manager's own PATH, and launchd gives an agent
`/usr/bin:/bin:/usr/sbin:/sbin`. A credential helper like `keyring` usually
lives in `~/.local/bin` or under Homebrew, where neither one looks. The
`$(keyring ...)` in your config then exits 127 and every sync fails, even
though the same command works in a terminal.

A desktop session may push its PATH to systemd after login. That is too late
for this: the worker starts as soon as the user manager does, a running process
never picks up the change, and a console login never pushes a PATH at all.

So `install` writes the `PATH` of the shell you run it from into the unit
(`Environment=`) or plist (`EnvironmentVariables`). Run it from a shell where
`codeeagle sync` works, and run it again if you change your `PATH`.

### Install from the binary you mean to keep

The service records the **path of the binary you ran `install` from**. Install
from your real installation:

```bash
cd /path/to/CodeEagle && make install    # installs to $GOPATH/bin
codeeagle service install                 # now records that path
```

Installing from a build inside a temporary directory or a git worktree records
a path that may not exist later.

### After upgrading

Re-running `codeeagle service install` is safe: it rewrites the file and
restarts the worker onto it, so do that after moving the binary. Otherwise a restart is enough, since each sync is
a fresh process:

```bash
systemctl --user restart codeeagle-worker.service   # Linux
launchctl kickstart -k gui/$UID/com.github.imyousuf.codeeagle.worker   # macOS
```

---

## 6. What triggers a sync

A sync happens when a watched file changes and the project then stays quiet
for `--settle` (30 seconds by default). A burst of changes — a build, a branch
checkout, a bulk copy — costs one sync, not one per file.

What the sync then indexes depends on the kind of directory:

- **A git repository**: everything that differs from `HEAD`, including files
  that are **modified, staged or untracked**, plus removing the ones deleted.
  You do not have to commit for your work to be indexed.
- **A plain directory** (a Documents folder, a photo library): every file whose
  modification time is newer than what the graph recorded.

A change arriving *while* a sync is running is not folded into it — the running
sync may already have walked past that file — so it is kept and syncs
afterwards.

---

## 7. Tuning it

```bash
codeeagle worker --settle 60s --concurrency 2
codeeagle service install --settle 60s --concurrency 2
```

| Flag | Default | What it is for |
|---|---|---|
| `--settle` | `30s` | How long a project must be quiet. Raise it if you save constantly, or if syncs are slow. |
| `--concurrency` | `1` | How many projects sync at once. One by default because a sync can saturate a GPU or spend money on a hosted model. |
| `--project` | all | Limit to named projects. |
| `--quiet` | off | Report only failures. |
| `--hot-window` | `336h` (14 days) | Watch a directory whose contents changed within this long; scan the rest. |
| `--scan-interval` | `10m` | How often directories that are not watched are scanned. A change there is seen at most this late. |
| `--max-watches` | a quarter of the system's limit | Most directories watched across all projects. |
| `--watch-all` | off | Watch every directory for as long as the worker runs, as before tiering. |

A project whose sync fails is retried with an exponentially growing delay, so a
broken configuration cannot spin.

---

## 8. Watching what it does

**Linux:**

```bash
journalctl --user -u codeeagle-worker.service -f
```

**macOS:**

```bash
tail -f ~/Library/Logs/codeeagle-worker.log
```

A healthy log looks like this:

```
18:54:31 Watching 153 director(ies) and scanning 1147 more every 10m for 3 project(s) (watch budget 16384); settle 30s, 1 sync(s) at a time
19:04:31 Syncing agentic-test-runner (/home/you/projects/agentic-test-runner)
         Sync complete: 1 files indexed, 5629 nodes, 18758 edges
19:06:48 Synced agentic-test-runner in 2m17s
```

`Watching ... director(ies) and scanning ... more` appears at startup, and
again whenever directories move between the two; if the number of projects is
lower than you expect, check `codeeagle worker --list` for skipped entries. A
line saying a directory could not be watched means the system's watch limit
was reached: the worker carries on, but that directory is not seen to change.

---

## 9. Troubleshooting

### Nothing is being watched

```bash
codeeagle worker --list
```

An empty list means the registry is empty. Run `codeeagle init` in each
project.

### A project is missing from the list

`--list` prints a reason for every entry it skipped — usually a `config.yaml`
that has moved or been deleted. Fix the path in `~/.codeeagle.conf`, or
re-run `codeeagle init` there.

### Files change but nothing syncs

- The path may be excluded. Check that project's `watch.exclude` and its
  `.gitignore`.
- The directory may not be listed under `repositories:` in that project's
  config. Being inside the project root is not enough.
- The settle period may not have elapsed; wait `--settle` plus a few seconds.

### `Cannot acquire directory lock` from another command

A sync holds an exclusive lock on the project's database while it runs, and
every reader a shared one, so neither can open the database while the other
has it. `codeeagle query` and similar can fail while the worker is syncing;
wait for the sync to finish and try again.

Both sides wait up to three seconds before giving up, and the MCP server holds
the database only while a tool runs, so an agent's session no longer keeps the
worker out. While a sync runs, the MCP `brief` and `show` tools answer from
what they last read and `find` reports that the index is busy.

### A sync never seems to finish, and memory climbs

Look for a directory under a configured repository that is filling with
files: a scratch area other tools write to, an unpacked archive, build output.
The worker syncs again whenever something changes, and a change that lands
during a sync is kept for the next one, so a directory that never goes quiet
keeps the worker busy indefinitely. Every file in it is indexed too, and the
graph grows with it -- 400,000 scratch files once became nine million nodes, two
hundred million edges and a 41 GB database. Badger maps that database into
memory, so the process looks as large as the files are.

Stop the worker, exclude the directory, and remove what was indexed:

```bash
systemctl --user stop codeeagle-worker.service
# add '**/Downloads/scratch/**' to watch.exclude in the project's config
codeeagle prune --path ~/Downloads/scratch --dry-run   # count it
codeeagle prune --path ~/Downloads/scratch
```

`prune` copies everything else into a fresh database and swaps it in, keeping
the old one beside it as `graph.db.before-prune-<time>` until you delete it.

### Syncs fail with `a program it runs is not on PATH`

A `$(...)` in the config ran a program the worker cannot find, usually
`keyring`. The error lists the PATH that was searched. Re-run
`codeeagle service install` from a terminal where `codeeagle sync` works, so the
service picks up that shell's PATH (see
[It runs with the PATH you installed it from](#it-runs-with-the-path-you-installed-it-from)).

### The service is installed but not running

**Linux:**

```bash
systemctl --user status codeeagle-worker.service
journalctl --user -u codeeagle-worker.service -n 50
```

**macOS:**

```bash
launchctl print gui/$UID/com.github.imyousuf.codeeagle.worker
```

A service that starts and immediately exits is usually pointing at a binary
that has moved. Re-run `codeeagle service install` from your real
installation.

### Syncs are slower than expected

Document and image model calls run in the background enrichment lane. Inspect
`sync --timings` to distinguish indexing, linking and vector work from queued
enrichment. `--concurrency 1` means projects queue behind each other.
# Package summary refresh

The main sync publishes deterministic package cards as node properties without
calling a model. Cards contain package docs, the package README's first paragraph,
exported signatures, endpoints, imports/importers and test names. Cards are kept
out of embedding text until retrieval evaluation approves a ranking change.
Incremental publication uses the changed/deleted files and their package and
import indexes. Proven private Go edits reuse the public card and refresh only
its body hashes; package membership is cache data in queue.db. README and public
surface changes rebuild the affected card. A full sync rebuilds all cards.

`agents.auto_summarize` defaults to false. When enabled, the daemon refreshes
package summaries after code publication. Body-only changes preserve freshness;
README/package-doc changes, three signature changes, or additions/removals of at
least ten percent of the exported surface queue work. Smaller deltas accumulate
against the last generated summary. Model/prompt changes queue low-priority work.
The old version stays visible with `stale`, `stale_since` and `surface_delta`
properties while a refresh is pending. Each response is published with its input
digests, prompt/model identity, timestamp and version in one package-node update;
a generation/digest check rejects a response if code moved during the call.

Priority combines surface-delta size and persisted package query hits. Defaults:
five seconds to settle, thirty minutes between package attempts, twenty calls per
rolling hour, and two dollars per UTC day. `agents.summaries` configures these
limits. Each attempt reserves $0.10 before constructing a client; failures and
uncertain calls retain that charge. This is a configured conservative accounting
reservation, not a provider invoice or a token-price estimate. Intent, attempts,
hit counts and spend survive restarts in the existing queue database.

`codeeagle summarize [--package P] [--force]` uses the same policy on demand on
the default branch. It may wait for the short settle delay, and reports queued
work when budgets or debounce defer it. `--force` bypasses freshness and debounce,
but keeps the default-branch guard and spending caps. Status reports stale summary
count and age p95 when summaries are enabled or a generated summary exists.
Branch results join default summaries at read time with `approximate=true`;
branch syncs never update fallback nodes. Packages without a default summary
have cards only.

