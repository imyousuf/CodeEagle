The daemon builds keyword postings once for its initial read scopes and lazily
loads existing branch scopes on first use. Token and exact-package postings use
the kit tokenizer and retain only IDs, names and packages per scope. Full nodes
for selected candidates are fetched through that scope in the request's read
transaction; doc comments, properties and metrics are never retained. Candidate selection keeps
the scan's existing filter-before-shadow behavior and predicate visit count, so
rarity weights, prefix credits and final scores stay identical. Direct CLI
reads retain the scan. Remote keyword calls select candidates inside the
owner's snapshot, including when a client supplies a process-local predicate.

Committed graph notifications contain the scope generation and node mutations.
Edge-only publications advance the postings generation without changing nodes.
The index retains the latest publication only: it serves a snapshot only when
every scope generation matches exactly. An older snapshot, or a snapshot taken
between commit and notification delivery, scans its own transaction instead.
No query mixes postings from different publications. Tests cover old snapshots,
concurrent writes, overlapping scopes and exact score equality.

Notifications use explicit mutations for hot node, edge and file writes.
Legacy administrative raw transactions (rescope/import/migration/deletion) emit
a constant-size scope reset, without enumerating or decoding any nodes. Postings
discard that scope immediately and rebuild it once when next needed, inside the
query's snapshot; generation mismatches still use the scan. The allocation-count
test measures 64 allocations per administrative transaction at both 16 and 1024
nodes; a real 128-node migration emits 256 resets (delete/write per node).
Notifications are delivered after commit, in commit order, and failed
transactions/retried conflicts do not publish events.

Paired benchmarks (`go test -race -run XXX -bench 'Benchmark(Keyword|Hybrid)Search'
-benchtime 1x -benchmem ./internal/cli/...`) use the Phase 0 fixture: seed 42,
256 tracked files, six packages, three commits, query `helper`, offline
32-dimensional bag-of-words embeddings. Startup and initial scanning are outside
the timer; both modes use the same graph and vectors. On AMD Ryzen 9 3950X:

| Benchmark | Scan | Postings | Scan bytes/op | Postings bytes/op |
| --- | ---: | ---: | ---: | ---: |
| KeywordSearch | 85.69 ms | 28.38 ms | 2,535,432 | 738,840 |
| HybridSearch | 158.27 ms | 45.93 ms | 4,689,120 | 2,419,168 |

These updated numbers include snapshot hydration of selected nodes after the
memory revision. The earlier full-node cache measured 73.57/1.25 ms for keyword
and 129.08/65.13 ms for hybrid. An earlier revised run (concurrent with memory
fixture setup) measured 120.87/17.61 ms and 122.21/46.11 ms respectively.
These one-iteration race-enabled runs are noisy; compare allocations as well
as timings. Snapshot hydration trades some candidate-selection latency for
substantially smaller retained memory.

`go test -race -run XXX -bench BenchmarkPostingsResident -benchtime 1x
./internal/cli/...` generates 5,000 files, 120 packages and three commits with
seed 42, then measures the same 19,757-node graph. The previous full-node
representation is reconstructed in test code, including token/package postings
and sorted vocabulary. Two GCs before and after each construction isolate the
retained Go heap delta, with the graph/vector handles kept alive for both modes:

| Representation | Retained heap | Bytes/node |
| --- | ---: | ---: |
| Full nodes (before) | 18,869,768 B | 955.1 |
| Compact (after) | 7,262,952 B | 367.6 |

This is a 61.5% reduction on this fixture. The measurement includes the entire
postings structure, not just its node table. It measures retained Go heap rather
than process RSS (which includes Badger, vectors, the allocator and race runtime).
Startup/rebuild still temporarily decode a scope through QueryNodes; retained
memory excludes that transient slice. Real repositories with longer source/docs
can save more; this fixture is not a measurement of opal-app.

Landing integration for p3-layers (outside this patch's scope): in
`internal/graph/embedded/layer_storage.go`, change the manifest-only Update
transaction from `s.update(func...` to `s.updateTracked(func...` with no mutation
arguments. That path publishes its generation without a node reset.

Before changing the search path, the existing internal/bench benchmarks measured
76.89 ms and 108.29 ms respectively. They continue to exercise the direct scan
fallback. These one-iteration race-enabled measurements describe this fixture,
not the production p95 latency target. Hybrid still includes vector and graph
ranking work. Repeat the paired benchmarks for comparisons on another machine.
