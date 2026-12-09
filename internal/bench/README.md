# Offline indexing benchmarks

Main-publication peak heap has a separate store-level regression benchmark:

```sh
go test ./internal/graph/embedded -run '^$' -bench BenchmarkPublishMainSynthrepoHeap -benchtime=1x -count=1
```

It parses a 30,000-file Go/Python/TypeScript synthrepo before timing publication,
then compares the frozen whole-mutation-plan implementation with bounded
journaling. A goroutine samples runtime.MemStats.HeapInuse every 5 ms and reports
`peak-heap-B` and `extra-heap-B` above the post-GC input baseline. Both arms keep
the input batch resident, so this isolates mutation planning rather than the
additional savings from streaming preparation. `BenchmarkPublishMainHeap` uses
a deterministic four-node/three-edge-per-file graph without parsing. These are
fresh-store publication benchmarks, not incremental-sync RSS measurements.
Run without other workloads for timing comparisons; confirm production RSS and
wall time separately on the authorized opal copy. Output is stdout only.

Isolate the writer profile, preparation mode, replay byte bound, soft runtime
limit, and journal codec with:

```sh
go test ./internal/graph/embedded -run '^$' -bench 'BenchmarkMain(WriterProfile|Preparation|ReplayBytes|SoftLimit)$' -benchtime=1x -count=1
go test ./internal/graph/embedded -run '^$' -bench BenchmarkJournalEncoding -benchmem -count=1
```

Writer and soft-limit pairs use 30,000 synthetic file replacements; preparation
uses 30,000 cached artifacts and also reports heap retained by the returned
batch after GC. Replay uses large value-log records to distinguish Badger's
transaction size estimate from actual retained Go bytes. The soft-limit
fixture is normally below 4 GiB, so that pair checks overhead, not memory
pressure at opal scale. These fixtures do not replace the real sync measurement.

Set `CODEEAGLE_TIMINGS=1` for stderr lines reporting main preparation (including
`streaming=true/false`), journal construction, replay, and cleanup separately.
Use `CODEEAGLE_TIMINGS_JSON=1` as well for the existing overall sync phase report.
The CLI summary-capture regression requires streaming preparation on this
production path. Sync applies a shared 4 GiB Go soft memory limit while active,
unless `GOMEMLIMIT` is set or the application already has a tighter limit;
it restores the previous limit when the last overlapping sync ends.

Run `make bench` to write Go's newline-delimited JSON event stream to
`$BENCH_OUT/baseline.jsonl`. `BENCH_OUT` defaults to
`bench-out/` in the repository (ignored by git); set it to any writable directory.
The command propagates test failures, retaining their diagnostics in the file.
Each run overwrites that file; use a different output directory to retain runs.

```sh
make bench BENCH_OUT=internal/bench/results
make bench BENCH_OUT=internal/bench/results-long BENCH_TIME=5x
make bench BENCH_PATTERN=KeywordSearch BENCH_TIME=3s
go test -race -run XXX -bench . -benchtime 1x ./internal/bench/...
```

Defaults use seed 42, six Go/Python/TypeScript packages, 256 tracked files and
three main commits from `synthrepo`. The p90 branch fixture grows to 1,089 files
so its mixed 1,800-path diff fits. Fixtures, databases and state live in test
temporary directories; no real repository is indexed. The provider is an
in-process deterministic normalized 32-dimensional bag-of-words embedder.
Docs auto-detection is bypassed with an explicit nil provider, and LLM linking,
summaries and relations are disabled. A pipeline smoke test rejects HTTP calls
and requires real nonempty keyword/vector results. Collected indexing errors,
vector fallback, unexpected empty queries and unexpected sync warnings fail a
benchmark. The existing branch-fallback `UpdatedOn` cleanup warning (`Key not
found` when deleting a main edge from a branch scope) is counted separately as
`fallback_edge_warnings/op` by branch/main-advance benchmarks; it is nonfatal in
RunSync and remains visible in the baseline rather than blocking measurement.

The JSON stream contains normal Go benchmark lines (`ns/op`, allocations and
custom metrics), platform/CPU information and test pass/fail events. It is Go's
standard `go test -json` format, not a JSON array. Inspect the `Output` fields or
feed their benchmark lines to benchstat. Defaults run one operation with `-race`;
this is a reproducible smoke baseline, not a production latency claim. Increase
`BENCH_TIME` for comparisons. Race instrumentation is included in all make runs.

| Benchmark | Timed operation | Setup outside the timer |
| --- | --- | --- |
| FullSync | Full RunSync including vectors, store open/close | Fresh repo and empty index per iteration |
| IncrementalSync/Files1,20,200 | RunSync over exactly N dirty source files | Initial main sync, append a distinct comment each iteration |
| NewBranch/P50_140Paths,P90_1800Paths | First RunSync on a previously unseen branch | Fresh repo, main synced, branch checked out; mixed edits/adds/deletes/renames |
| MainAdvance/LiveBranches0,N | RunSync after a 20-file main commit | Main and N live branches synced, return to main and commit changes |
| KeywordSearch | Keyword pass over the graph | Sync, open and warm search |
| HybridSearch | Real vector search + keyword + graph ranking | Sync, load HNSW and warm search |
| Linker | RunAll with nil LLM, rerunning all deterministic phases | An already linked graph from RunSync |
| VectorReconcile/Churn0,20 | Reconcile and Save, including HNSW rebuild after deletions | Full vectors; optionally replace 20 function nodes each iteration |
| ConcurrentSavesAndQueries | Parallel saves/indexing and queries in each worktree | Linked attached/detached worktrees, separate views/indexers/sync states |
| CheckoutStorm | Parallel detached checkouts + syncs, with concurrent queries | The same worktree fixture and multiple committed branch variants |
| ReopenIndex | Reopen persisted graph/vectors and run the first query | Synced, closed databases |

Each concurrency operation starts one save/sync and four keyword queries (each
also performs an error-returning graph Stats read) per worktree behind a common
start barrier. It reports `save_p95_ns`, `query_p95_ns`, `queries/op`, and
`worktrees`. Checkout storm workers cycle different branch commits and sync
after each checkout. These measurements include scheduling, disk writes and
core sync work. Collected per-file errors are checked after workers finish.

Concurrency benchmarks deliberately
use borrowed views over one shared Badger handle, bypassing CLI database-open
locks; they measure core concurrency, not separate CLI processes or snapshot
correctness. RunSync benchmarks now publish sparse branch manifests;
MainAdvance measures pinning their old main blobs before atomic graph/link
publication. ReopenIndex is a persistence-restart baseline, not a daemon restart.
These are explicit workloads to rewire as later phases add the daemon/layers.
The concurrency harness publishes production manifests through its indexers,
serializes code publications with one owner mutex, and reads each current view
inside a snapshot. It measures the layered core, without socket transport.

Increase fixture size with `CE_BENCH_FILES` (minimum 256), worker count with
`CE_BENCH_WORKTREES` (default 4), detached workers with `CE_BENCH_DETACHED`
(default 1, less than workers), and main-advance scopes with
`CE_BENCH_LIVE_BRANCHES` (default 3). For example, `CE_BENCH_FILES=36000
CE_BENCH_WORKTREES=250 CE_BENCH_DETACHED=84 CE_BENCH_LIVE_BRANCHES=299 make bench`
is disk/time intensive and should only run deliberately. Package count remains
six so workload changes are limited to these documented axes. Cold benchmarks
create a fresh fixture per iteration; larger calibration counts also multiply
fixture preparation and temporary-disk usage.
