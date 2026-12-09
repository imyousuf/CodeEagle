# Layer vector implementation and measurements

The application adapter serves CLI, daemon, raw vector search and hybrid search
through `SearchInView`/`SearchView`. Each layer's immutable exact segment is
built from the existing embedding cache. Main's HNSW is never copied into a
layer. Branch/dirty background work fills cache entries only; immutable segments
are prepared lazily from them. Reads do no document embedding.

Cache identity includes provider, model, instruction fingerprint, dimensions,
exact chunk text, and the snapshot's manifest. A manifest fingerprint prevents
generation reuse after retirement or graph reattachment from reusing old masks.
Complete segments survive unrelated cache fills; incomplete segments retry when
the cache revision changes. The cache retains at most 128 layer entries and
removes an older entry for the same scope. Active requests own their immutable
segments independently. Detached readers prepare their segments before closing
vec.db, then can attach a new graph for the same manifest.

`cm NUL nodeID NUL chunkIndex` sidecars store `file_path` and `text_hash` with
each node's chunks atomically. Their in-memory map permits masking before node
hydration. A bounded background pass backfills at most 256 legacy chunks, with
a text-hash comparison in its write transaction. Every final candidate is
validated against the visible node. Embedding-cache GC also roots all live
manifest chunks; if root collection fails or times out, nothing is swept.

Daemon responses count missing layer nodes as pending embeddings, including cache-only
reads before a job is registered. Budget-deferred work persists through the
existing background continuation. `vector_search_exhausted` is an optional
protocol-v1 response field; old clients ignore it and old daemons omit it.

## Exact scoring at p90 size

AMD Ryzen 9 3950X. Deterministic synthetic vectors, top 20, three iterations.
The benchmark includes exact scoring, bounded top-k selection, merge, point
joins and hash validation. It excludes cache preparation, manifest decoding and
provider/network latency. Three samples describe variability, not a production
p95 guarantee; p95 below is the maximum of the three samples.

Commands:

```text
go test -race -count=1 -run XXX -bench BenchmarkLayerExactP90 -benchtime 3x ./pkg/kit/vectorstore/...
go test -count=1 -run XXX -bench BenchmarkLayerExactP90 -benchtime 3x ./pkg/kit/vectorstore/...
```

The non-race command is the explicitly requested comparison for a race run that
misses 300 ms; ordinary test and benchmark runs keep the race detector.

| Chunks | Dimensions | Race mean / max, ms | Non-race mean / max, ms |
| ---: | ---: | ---: | ---: |
| 20,000 | 768 | 195.7 / 215.0 | 13.4 / 13.7 |
| 40,000 | 768 | 380.2 / 400.7 | 26.2 / 27.4 |
| 20,000 | 1,536 | 374.9 / 383.9 | 25.4 / 26.3 |
| 40,000 | 1,536 | 734.4 / 742.6 | 55.8 / 69.9 |

40k misses the 300-ms budget under race instrumentation. Production scoring is
below 70 ms in these samples, leaving room for manifest/graph work and the
query provider, which must still be measured end to end. If a race-build
latency requirement remains, the next measured step is a bounded parallel dot
product over immutable contiguous vector blocks (2/4 workers), followed by a
merge of local top-k heaps; benchmark it under concurrent queries to avoid
trading latency for CPU oversubscription. Keep a scalar reference for parity.
No HNSW lazy-delete or compaction change was justified by reconcile results.
The lead accepted the non-race numbers for this activity and requested no
parallel scoring workers now.

## Existing benchmark suite

`go test -race -count=1 -run XXX -bench . -benchtime 1x -benchmem ./internal/bench/...`
passed in 74.199 seconds. No network or real model was used.

| Benchmark | Measured, ms | Requested bar, ms |
| --- | ---: | ---: |
| HybridSearch | 180.1 | 198 |
| VectorReconcile / Churn0 | 28.0 | 32 |
| VectorReconcile / Churn20 | 166.3 | 187 |
| KeywordSearch | 132.3 | 91 |
| Concurrent saves, query p95 | 217.7 | 300 |
| Checkout storm, query p95 | 265.9 | 300 |

A separate 3x repeat measured KeywordSearch 116.2 ms and HybridSearch 200.9 ms.
Keyword misses the supplied bar, and repeated hybrid is slightly over. The
keyword implementation is untouched: this activity changes only the vector
adapter in internal/search/search.go. The lead measured head 4533c78 three times
on the baseline host: keyword 116/85/88 ms and hybrid 187/166/169 ms. The lead
accepted these measurements as within race-run noise and will rerun the
benchmarks back to back at landing. The table retains the measured misses
rather than claiming the original absolute bars passed.

Other 1x results: full sync 2,991.7 ms; incremental 1/20/200 files
235.3/347.9/1,037.3 ms; new branch p50/p90 275.7/2,654.6 ms; main advance with
0/3 live branches 1,098.1/1,310.4 ms. All branch cases had zero fallback-edge
warnings in this run.

## Verification and landing checks

Vector/format, search, layers, daemon, kit vector tests and e2e passed with
`-race`; focused tests cover real branch and dirty-worktree background fills,
pending counts, immutable old snapshots, rename/deletion masks, cache budget and
model isolation, detached readers, GC roots, adaptive exhaustion and masking
before hydration. Lint and formatting checks passed during implementation.

The format golden gains exactly 15 `cm` sidecar records: 13 for `big`, one for
`esc`, one for `topic`. Existing records are byte-identical, enforced by the
additive updater. The CLI vector golden file remains untouched. With the
lead's scope approval, its dumper excludes `cm NUL` keys; vector format tests
pin those records independently.

The standalone kit build was automatically rejected before execution because
the command's cwd was the kit subdirectory rather than the workspace root.
I could not run the standalone kit check. The lead will run `make modules-check`
at landing, including GOWORK=off CGO_ENABLED=0 build, vet and tests. No retry
through an alternate command or modified permissions was attempted.

Kit files to push and re-pin: store.go, update.go, layered.go,
metadata_backfill.go, README.md, layered_test.go and layered_bench_test.go, all
under pkg/kit/vectorstore. No module, sum, work or replace directive changed.
