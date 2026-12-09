# Agent evaluation runner

The runner supports `A` (grep/read), `B-cli` (adds the CodeEagle wrapper), and
`B-mcp` (adds only the CodeEagle MCP server). The question and citation suffix
are identical across arms. Prompt snapshots, hashes, question snapshots, model,
Claude version, binary SHA, CE commit, repository HEADs, index generation,
random seed, and exact session commands are stored in `agent-manifest.json`.

From the repository root:

```sh
go run ./tools/agenteval agent --dry-run --arms A,B-cli,B-mcp \
  --set eval/questions/ce-smoke.jsonl
```

Dry-run reads configuration and prints commands; it does not run Claude, make
directories, log in, or prepare an index. The displayed prompt and wrapper paths
are files that a live run would create. The smoke set has draft gold and no
rubric: it is suitable for dry-run, not a paid evaluation. Live runs require
3–6 rubric items per question. Both `item` and the shared schema's `text` spelling
are accepted, with `evidence` as a repository-relative `path:line`.

Prepare the evaluated **copy** with the existing `prepare` command first. Then:

```sh
go run ./tools/agenteval agent --repo /scratch/ce-copy \
  --set /scratch/questions-verified.jsonl --out /scratch/agent-pilot \
  --prepared /scratch/prepared/manifest.json --binary /scratch/bin/codeeagle \
  --ce-commit FULL_BINARY_SOURCE_COMMIT --arms A,B-cli --reps 1
```

Use a five-question set for the pilot; a twenty-question set and `--reps 2` for
dev; `--reps 3` for the full run. `--set` is a JSONL path, not a named-set alias.
Private question sets, including all Opal data, must have an external output
directory. A run directory must be new; replay does not overwrite agent output.
No live subscription calls are made by the unit tests.

`eval/config.yaml` pins the agent model and expected Claude version. A live run
checks `claude --version` before starting. It uses `claude -p --safe-mode`, never
`--bare` or an API key. `--auth-home` defaults to the owner's HOME. Each session
gets a fresh HOME with only a symlink to `.claude/.credentials.json` and minimal
onboarding state; user hooks, plugins, settings and memory are not copied. This
currently requires Claude's Linux file-backed subscription login. The executable
must be runnable with `/usr/bin:/bin` as PATH. Claude still sees repository
instructions, consistently across arms. Safe mode and explicit tool allowlists
are the runtime boundary, not an OS-level filesystem sandbox.

The generated `codeeagle` wrapper overrides HOME with the prepared **index** HOME
and passes its explicit config. It is on PATH only for B-cli. B-mcp uses that
wrapper by absolute path in a strict MCP config; A has an empty MCP config.
No tool grants include Task/Agent, Edit, Write, or Web. Tool call classification
counts compound shell commands as `bash_other`, rather than guessing their work.

At most three sessions, including judges, run concurrently. Retries use bounded
exponential backoff and keep their pool slot. The full per-session budget is
reserved before launching, and remaining budget is passed using
`--max-budget-usd` on each attempt. This can stop conservatively before the total
ceiling if insufficient unreserved budget remains. Missing cost on interrupted
sessions is charged at the remaining ceiling; a rate-limit rejection with no
stdout is the only no-cost exception. Claude enforces its cap at request
boundaries, so a single request can exceed its requested cap; the harness records
actual reported cost and starts no further sessions when reservations no longer
fit. Run directories are not safe for simultaneous harness invocations.

Question order is seeded and arms are interleaved. All repository copies get a
`git grep` page-cache pass; warm runs also issue a CodeEagle symbol request before
measurement. For a separate cold-daemon pass, supply `--cold-reset /absolute/hook`.
The runner forces serial sessions and calls the hook before each episode with
`CE_EVAL_HOME` identifying the owned index HOME. The hook must stop **only that
eval daemon** and must return when stopped. The harness does not invent or run a
global process-kill command. Page caches remain warm. Cold/warm results are
labelled and cannot be paired together.

Branch questions require `--worktrees mappings.json`, a JSON object mapping each
question's `branch` to an existing repository copy. The prepared CodeEagle config
must cover those worktrees. The agent runs from the named worktree, and its HEAD
is recorded; the harness neither creates nor switches worktrees.

Each `qid/arm/rep.jsonl` is the final raw stream. `.attempt-N` files preserve prior
rate-limited attempts, `.stderr` files preserve diagnostics, and `.meta.json`
captures metadata and total metrics. `results.jsonl` includes all token classes,
turns, per-tool calls and output characters (Unicode code points), final answer,
FILES/SYMBOLS, reported duration, wall duration including backoff, and cost.

The judge is blind to arm labels. It runs `opus` with no tools, a strict empty MCP
configuration, the fixed judge prompt, evidence snippets, declared context files,
and a JSON schema. Scores are 0, 0.5 or 1; question score is their mean and answered
means at least 0.6. FILES recall and nonexistent/out-of-range path:line citations
are checked independently. A symlink cannot take evidence reads outside the copy.

```sh
go run ./tools/agenteval agent --replay /scratch/agent-pilot
go run ./tools/agenteval grade --replay /scratch/agent-pilot
go run ./tools/agenteval grade --calibrate /scratch/hand.jsonl \
  --graded /scratch/agent-pilot/grades/SESSION/graded.jsonl
go run ./tools/agenteval report --agent \
  --graded /scratch/agent-pilot/grades/SESSION/graded.jsonl --out /scratch/report
```

Replay reparses saved streams and invokes **only judges**, using snapshotted
questions and prompt. Previous agent and judge costs count against the run's
total cap. Each grading pass writes a new `grades/SESSION` directory. Repository
HEAD drift is refused; keep the copies unchanged until grading is complete.
Calibration hand rows are `{qid, arm, rep, items:[0,0.5,1]}` with scores in rubric
order. Agreement is exact item agreement; trusted means at least 0.85.

Reports include matched per-question means over repetitions, B-minus-A
differences, and seeded 10,000-sample percentile bootstrap 95% intervals over
questions. Repetitions are not independent bootstrap observations. Results pool
into relations, where/flow, config, and overview. Failed/missing pairs are listed
explicitly and do not support superiority claims. A single-question interval is
descriptive, not evidence of generalization. Existing retrieval `report` remains
available without `--agent`. The root Makefile's agent target remains a lead
integration task; the CLI commands above are the runner's direct interface.

The checked-in fixtures are small, sanitized stream-format and judge examples,
not a claim of a completed live evaluation. No private corpus is in fixtures.
