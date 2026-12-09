# Scoped linking

`CaptureChanges` wraps the indexer's graph store. Before `ReplaceFile` or
`DeleteByFile` it captures old symbol names, indexed referrers and incoming edge
owners. After parsing, `Sources` adds referrers of new names (including unresolved
references). Existing incoming owners cover non-name dependencies. New symbol
names invalidate matching test functions; new paths invalidate matching test
files and symlinks. Router/API changes invalidate route/call sources, and
manifest changes invalidate dependencies where normalization prevents an exact
name lookup. Ordinary body edits do not invalidate whole source types.
No indexer hooks or persistent change journal are required.

`Resolver.ResolveFile` / `ResolveFiles` return edges without mutating the input
graph. The resolver reads source files and point `idx:sym` candidates and replays
persisted call references, including references cleared by legacy linking.
Existing phase functions supply the rules for calls, tests, imports, nominal
implements, protocols, endpoints, API calls, dependencies and symlinks. Router
paths are computed in the private candidate table. Service, endpoint/router and
manifest tables are loaded only for source rules that need them. Indexed stores
never scan the whole symbol graph; legacy Store adapters without the index
capability retain a full-query fallback. A test rejects target scans for calls.

The resolver and dependency tracker now depend on graph/index interfaces, not
the embedded store. `FileIndexEntry` is shared by the embedded alias, preserving
the persisted format and existing method signatures. Embedded layered reads use
this exact resolver with snapshot-aware point lookups. Core rule tests use the
kit memory store to avoid an import cycle; the unchanged scoped parity and
service integration assertions still run against Badger as external tests.

Layer resolution is cached by the ordered view generations (including main),
with adjacency indexes for subsequent reads. The focused performance benchmark
is `BenchmarkLayerResolution` in `internal/graph/embedded`: 140 and 1800 source
paths, warm parse artifacts, cold resolved edges, followed by cached GetEdges.
Run with `go test -race -run NONE -bench BenchmarkLayerResolution -benchtime 3x -benchmem ./internal/graph/embedded`.

`RunScoped` publishes edges grouped by reference owner. `owner_path` identifies
the file producing the relationship, including service aggregate dependencies.
`linker_lane` separates foreground/background edges from parser output.
`ReplaceLinkedEdges` uses the owner index and one transaction per file; parser
nodes and edges and incoming edges owned by other files survive. Oversized
transactions fail atomically. Main is the only sync scope that materializes
links; feature views resolve links on reads without materialization.

Known service-to-file membership is maintained by the scoped resolver, so file
replacement, addition and rename do not wait for background discovery. New
service discovery still runs globally. Freshly resolved edge IDs supersede old
provenance from the other lane instead of being overwritten by it.

The synthrepo parity test bootstraps services once, then asserts the complete
edge set (including semantic properties) immediately after scoped linking for
edits, target renames, file additions, deletions and renames. No background
refresh runs between each mutation and its assertion. Maintenance runs only
afterward, with a second assertion that it did not repair/change foreground
results. Provenance is checked independently by the service/call tests.

Sync queues a coalesced `global-link` job. `codeeagle link` explicitly runs global
services, structural Go implements, duplicates, documents and meeting mentions,
then refreshes foreground edges against the discovered services. Global edges
are approximate until that job runs. `RunAll` remains available for legacy
callers and as the parity oracle. No model is used by scoped/background linking.
