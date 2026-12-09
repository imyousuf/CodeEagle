# Package-card follow-up measurements

Offline synthrepo fixtures, deterministic embedder, AMD Ryzen 9 3950X,
`go test -race -count=1 -run XXX -bench . -benchtime 1x -benchmem ./internal/bench/...`.
This ran after the race suite and lint completed. It exercises all benchmarks,
including the branch cases that failed in the first submission.

The required `make bench` invocation was rejected by automatic approval review
(uncertain command, confidence below its floor), including the invocation with
`BENCH_OUT=internal/daemon/summaries/bench-results`. These direct Go results do
not claim that the make target ran or generated its JSON artifact.

| Case | Lead's head measurement | First submission (lead) | Revised, seconds |
| --- | ---: | ---: | ---: |
| Files1 | 0.42 | 0.78 | 0.470 |
| Files20 | 1.22 | 2.67 | 1.349 |
| Files200 | — | — | 5.278 |
| FullSync | 3.4 | 4.5 | 3.745 |
| NewBranch P50 | — | failed | 3.175 |
| NewBranch P90 | — | failed | 13.982 |
| MainAdvance, no live branches | 1.4 | 2.6 | 1.371 |
| MainAdvance, three live branches | — | failed | 1.892 |

The lead's figures are supplied review measurements, not a rerun of that head
in this workspace. The revised Files1 and Files20 samples are respectively
12.0% and 10.6% above those figures: close to, but outside, the requested 10%
limit. A separate three-iteration run measured Files1 0.370 s, Files20 1.452 s,
and Files200 6.244 s, showing the variance of these short runs. No percentile or
target-shape latency claim follows from these small fixtures.

Selected raw final-run lines:

```text
BenchmarkFullSync-32                            1 3745284840 ns/op       256.0 files/op
BenchmarkIncrementalSync/Files1-32              1  470309062 ns/op         1.000 files_changed/op
BenchmarkIncrementalSync/Files20-32             1 1348912852 ns/op        20.00 files_changed/op
BenchmarkIncrementalSync/Files200-32            1 5278418797 ns/op       200.0 files_changed/op
BenchmarkNewBranch/P50_140Paths-32              1 3174887651 ns/op       140.0 diff_paths/op
BenchmarkNewBranch/P90_1800Paths-32             1 13982361526 ns/op     1800 diff_paths/op
BenchmarkMainAdvance/LiveBranches0-32           1 1371402645 ns/op        20.00 files_changed/op
BenchmarkMainAdvance/LiveBranches3-32           1 1891730250 ns/op        20.00 files_changed/op
```

NewBranch still reports the existing fallback-edge warning counters (206 P50,
375 P90); it completes successfully. MainAdvance reports zero such warnings.

Card publication now queries affected file/package indexes, captures deleted
owners before replacement, and caches Go membership separately in queue.db.
Proven private edits reuse public facts and point-read current file hashes.
README changes invalidate that proof. A query-count regression test rejects
unscoped scans, and a cache test rejects even package expansion for a private
edit. Full sync and explicit on-demand summarization may enumerate packages.
Rare model/prompt policy changes also enumerate package metadata once, then
reuse stored cards to enqueue freshness decisions.
