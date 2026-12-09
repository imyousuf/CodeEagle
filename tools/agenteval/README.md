# Agent evaluation

The standalone module's shared contract is `schema/schema.go`. Question sets are
JSONL; probes use `{ "verb": "callers", "query": "ResolveIdentity", "manual": true }`.
Rubric items use `text`, `evidence` (`path:line`), and optional `identifier`.
`gold.files` is the retrieval denominator; `required_files` is the minimal answer.
Do not mark draft gold verified automatically. Opal sets and rubrics must remain
outside this repository and are supplied with `--set`.

Run from this directory with `GOWORK=off CGO_ENABLED=0 go test ./...`.
The root Makefile provides `eval-retrieval`. The root `go.work` also permits
`go run ./tools/agenteval gold check --set PATH --repo COPY` from the repo root.

```
make eval-retrieval EVAL_SET=eval/questions/ce-smoke.jsonl
make eval-retrieval EVAL_SET=ce EVAL_GATE=callers MIN_P=0.95 MIN_R=0.95
```

The default CE copy is `/media/new-files/scratch/claude/opal-eval/ce-pin` at
`1e11f2f`. Missing checkouts are created as detached worktrees from `EVAL_SOURCE`
(default: this repository); missing `EVAL_BINARY` (default `bin/codeeagle`) is
built from that pinned checkout. Existing checkouts and binaries are preserved.
An existing run manifest forbids recreation of missing inputs. Override
`EVAL_REPO`, `EVAL_HEAD`, `EVAL_SOURCE`, `EVAL_BINARY`, `EVAL_BINARY_SOURCE`,
`EVAL_HOME`, and `EVAL_OUT` to use another scratch layout. `EVAL_SET=ce` selects the
four-question draft smoke set; the larger question set belongs to E2.

`EVAL_OUT` selects the run directory (default `eval/runs/<UTC timestamp>`).
The default index HOME is a short temporary directory recorded in the manifest,
with a generated explicit config
whose only repository is the evaluated copy. `prepare` initializes a separate
project within HOME, syncs, runs the worker once, and records status and index
generation. It leaves no background process. `--home` supports a caller-selected
scratch index HOME. Agent HOMEs are owned by the agent harness.

Result directories may have long paths; the index HOME cannot, because the
worker binds a Unix socket below it. Default HOME allocation respects a short
`TMPDIR`, falling back to `/tmp` when needed. Rerunning an existing run reuses
its manifest HOME. The index persists for inspection/reuse; remove it after the
run is no longer needed. Explicit `--home` paths that would exceed the portable
socket path limit fail early with guidance to choose a shorter path. Git and Go
build commands inherit the caller's HOME and module/build cache configuration;
only CodeEagle runtime commands use the isolated HOME.

CLI `prepare` and `retrieval` accept the equivalent `--repo`, `--head`,
`--source`, `--binary`, `--binary-source`, `--home`, and `--out` flags. For example:

```
go run ./tools/agenteval prepare --source . --repo /scratch/ce-pin \
  --head 1e11f2f --binary /scratch/bin/codeeagle --home /scratch/home/index \
  --out eval/runs/prepared
```

Creation requires a local source repository containing the requested commit.
Building requires the normal CodeEagle Go/cgo toolchain. `--binary-source` can
select a separate CodeEagle checkout for testing a newer retrieval implementation
against the pinned source. The run manifest pins the resulting executable hash.

For an existing prepared Opal index, supply an external question set,
`EVAL_REPO=<opal-copy> EVAL_HEAD=8f7d8aa436 EVAL_DB=<index-HOME>`.
`EVAL_DB` means index HOME, not the raw graph directory. CLI callers can instead
pass `--db <graph-directory> --config <config.yaml>`. Both modes record and
validate HEAD/binary identity in the run manifest. Reusing a run with a changed
HEAD, binary SHA256, copy, HOME or config path is refused.

The JSONL contains every probe, skip, error, output text and measured metric,
plus one question record containing distinct-file unions in probe/output order.
`retrieval.md` aggregates question metrics by category. Grep ranks files by hit
count, with lexical ties; it searches the same identifier terms and uses fixed
strings with whole-word matching. Symbols use whole-identifier textual recall.
Empty gold denominators score 1. A missing CLI verb is skipped, never substituted
with a different operation. Command failures remain visible in JSONL.

```
go run ./tools/agenteval oracle --repo COPY --symbol DetectDefaultBranch
go run ./tools/agenteval oracle --repo COPY --symbol graph.Store --relation impls
go run ./tools/agenteval oracle --repo COPY --symbol Type.Method --dispatch
```

The oracle loads test variants too, deduplicates their sites, and requires a
type-correct checkout. It analyzes packages using the caller's Go build
environment; analyzing CodeEagle's cgo parsers requires its normal cgo toolchain,
even though this harness itself builds without cgo. Static function-value calls
are not static callees; their identifier references are returned by `refs`.
CHA reports conservative possible interface targets separately from static calls.
The caller gate compares distinct caller definition `file:line` pairs because
CodeEagle returns function nodes, while the oracle preserves each expression's
position. It grades the recorded retrieval output, without rerunning the probe.

`gold check` checks tracked HEAD paths, compiler Go definitions, and evidence
lines. Python definitions use Python 3's `ast`; JS/TS definitions require Node
and `typescript` resolvable in the evaluated copy. Missing parsers or invalid
source produce errors rather than silently accepting regex matches. Run on a
clean pinned checkout so parsed contents correspond to HEAD. Gold verification
and rubric approval remain human decisions.

`report --out RUN` regenerates Markdown from retrieval JSONL. `agent`, `grade`,
and `benchcmp` are explicit reserved commands for E2 and currently return errors.
