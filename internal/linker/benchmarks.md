# Scoped linker measurements

Linux/amd64, Ryzen 9 3950X (32 logical CPUs), one iteration with `-race`.
Fixture: seed 42, 256 files, six packages, three commits, deterministic 32-dim
bag-of-words embedder. No model or network calls.

## Phase split

BenchmarkSyncPhases/Files1 and /Files20 invoke RunSync with the CLI's --timings
option (WithTimings) and CODEEAGLE_TIMINGS_JSON=1. Nanoseconds from JSON converted
to milliseconds; setup/close is total minus named phases.

| Phase (ms) | Before Files1 | After Files1 | Before Files20 | After Files20 |
|---|---:|---:|---:|---:|
| index | 19.727 | 21.692 | 195.743 | 220.739 |
| summarize | 0.003 | 0.006 | 0.004 | 0.007 |
| linker | 511.280 | 79.923 | 456.072 | 533.810 |
| enrichment | 63.724 | 30.037 | 38.089 | 30.861 |
| vectors | 121.872 | 186.745 | 141.736 | 143.784 |
| relations | 0.002 | 0.005 | 0.002 | 0.003 |
| cleanup | 9.551 | 14.154 | 9.181 | 11.844 |
| stats | 135.636 | 203.276 | 132.014 | 132.804 |
| setup/close | 48.235 | 97.226 | 53.123 | 117.967 |
| total | **910.030** | **633.064** | **1025.964** | **1191.819** |

One file meets the 0.88s Phase 0 target. Linking falls 84%, to 12.6% of total.
An independent standard internal/bench Files1 run measured 0.541s. These are
single-shot measurements with machine noise, not a latency distribution.

Before means pre-activity RunSync wiring: raw store passed to the indexer and
RunAll after changed/full syncs, without dependency capture, scoped resolution
or global-job enqueue. This wiring was temporarily restored for measurement,
then the final patch restored. Command review rejected reading HEAD through
git show, so this is a controlled wiring comparison, **not an independently
checked-out feature/fast-index revision**. The legacy rule methods have the new
nil-source-selection checks and explicit aggregate owners in both measurements.
The lead can reproduce against that exact revision with the same benchmark.

Twenty files still regress 16%: capture adds index time and replacing symbols
deletes incoming edges that must be restored for referrers. Invalidation is now
restricted to router/API or manifest changes, matching test names for newly
available symbols, and test/symlink paths for new files. Exact-name ref keys can
also return callers in other packages; finer dependency keys could reduce this.

## Phase 0 comparison

Baseline: internal/bench/results/baseline.jsonl, before earlier Phase 1 changes;
these whole-pipeline numbers cannot isolate this patch. Legacy full-sync wiring
on the current tree measured 2.447–2.584s, already 55–64% slower than Phase 0.
The lead earlier measured roughly 40% from reference/owner bookkeeping. New
linker paths bypass AddEdge owner lookup and commit edges once per owner file.
Full sync remains slower than legacy wiring; the one-file improvement does
not eliminate this remaining regression.

| Benchmark | Phase 0 seconds | Final seconds |
|---|---:|---:|
| FullSync (256 files) | 1.579 | 3.405 |
| IncrementalSync/Files1 | 0.877 | 0.541 |
| IncrementalSync/Files20 | 1.083 | 1.577 |
| IncrementalSync/Files200 | 2.785 | 4.643 |
| NewBranch/P50_140Paths | 2.345 | 2.651 |
| NewBranch/P90_1800Paths | 10.886 | 10.389 |

Standard incremental runs follow point lookup/narrow invalidation; phase
timings include the later empty-write avoidance. The discarded full-snapshot
prototype measured FullSync 3.746s and Files1/20/200 1.699/2.095/5.162s.
Final branch runs skip dependency capture entirely because only main links;
they retain 200/369 pre-existing parser fallback-edge warnings for p50/p90.

Commands: go test -race -run XXX -bench BenchmarkSyncPhases -benchtime 1x
./internal/linker/...; standard benchmarks use -benchmem in ./internal/bench/...,
selecting BenchmarkFullSync, BenchmarkIncrementalSync and BenchmarkNewBranch
separately. make bench BENCH_OUT=internal/linker/bench-results was attempted but
automatic review rejected it as uncertain. No baseline/golden file overwritten.

## Reviewer correction: foreground service membership

After adding scoped service-to-file membership and moving parity assertions
before background work, a fresh `-race -benchtime 1x` Files1 run measured
**0.570s** (JSON total 569.837ms), with **62.647ms** in linking. The remaining
phase values were index 29.064ms, summarize 0.007ms, enrichment 75.983ms, vectors
120.656ms, relations 0.002ms, cleanup 13.785ms and stats 171.365ms. It still meets
the 0.88s target. This run also printed the CLI timings table and worker JSON.
No earlier baseline or measurement table above was regenerated.
