# View correctness

These tests use disposable synthrepo repositories and the real layer-enabled
SyncFiles path for main, committed and dirty views, Go/markdown parsers, Badger
BranchStore and the shared resolver. They never invoke a
model. The fixture adds uniquely named symbols to the generated multilingual
repository; the assertions deliberately focus on Go and markdown.

Read coverage includes exact function name/path sets through QueryNodes,
keyword search and the same Hybrid engine used by rag; exact outgoing call
counts/targets through GetEdges; document retrieval and the public CLI find
command (including folding sections to documents). The CLI subprocess uses an
explicit config and disposable HOME. The rag command itself currently requires
an embedding provider, so the test uses its engine with an empty vector source.
This pins keyword fallback, not vector-version correctness.

Enable the gates in these activities, preserving the expected results:

| Activity | Tests |
| --- | --- |
| p3-mask (enabled) | Changed functions/files in branch, attached, detached and dirty views; multi-scope filters |
| p3-edges (enabled) | Dropped calls and preserved cross-file calls after function/file edits in all four views; explicitly pinned symbol/call after main deletes it |
| p3-advance (enabled) | Main deletes a symbol and branch keeps the symbol and its incoming call; first-seen parse failure masks main, reports an error, and recovers on retry |

The later gates include their earlier identity/layer prerequisites. Each gated
scenario was run without its skip during p0 and failed on the existing code.
Main repeat-sync, branch additions, scope precedence/fallback, edge fallback and
prefix limits run today. Detached identity and repeated sync/cleanup were
enabled by p1-identity.

The centralized read adapter also exercises the structured symbol API:
find_symbol returns the same exact function/path set, and refs/callers for
ViewKept return only ViewCaller when call is true, otherwise no callers.
When main deletes the target but leaves the caller's source unchanged, refs
retains its unresolved reference while callers has no resolved edge.
Cross-file preservation
assertions are retained in TestChangedViewCalls; node/file cases run all query,
keyword, rag and CLI find assertions. Cross-file cases now also run. Production
sync uses the indexer's layer path, without fixture-only manifest publication.

Additional production CLI cases cover lazy `--branch` query/find without a
checkout, mixed git/non-git configurations (default-scope documents remain
visible beneath every branch), shared-database legacy migration followed by
another configuration's lazy acquisition, and rebuilds after a repository's
documented graph-path prefix changes with configuration cardinality. Migration
status distinguishes proven pending repository IDs from unresolved legacy path
hints; missing provenance is never inferred from a basename alone.

Smoke regressions use synthrepo's custom default branches, branch-only clones
and several non-code documents in one directory. They cover remote-only default
refs and shared directory nodes/edges surviving deletion in main and layers.
The worker save test starts the public CLI daemon with an isolated registry,
indexes main, attached and detached views, then edits each without `--fresh`.
It also discovers a worktree created after worker startup. Each save reports its
measured visibility latency; the assertion allows two seconds for CI scheduling
slack against the one-second target. Separate CLI/MCP tests cover explicit
`--fresh` on find_symbol, refs, callers and impls.

Run: go test -race -count=1 ./internal/e2e/... ./internal/graph/...
