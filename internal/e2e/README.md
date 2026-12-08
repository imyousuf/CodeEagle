# View correctness

These tests use disposable synthrepo repositories and the real SyncFiles for
main, Go/markdown parsers, Badger BranchStore and calls linker. Other views use
the landed committed/dirty layer builders and publish manifests. They never invoke a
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
| p3-advance | Main deletes a symbol and branch keeps the symbol and its incoming call |

The later gates include their earlier identity/layer prerequisites. Each gated
scenario was run without its skip during p0 and failed on the existing code.
Main repeat-sync, branch additions, scope precedence/fallback, edge fallback and
prefix limits run today. Detached identity and repeated sync/cleanup were
enabled by p1-identity.

When p2-search introduces find_symbol and refs, extend the centralized
assertView read adapter with those public tools: find_symbol must return the
same exact function/path set, and refs for ViewKept must return only ViewCaller
when call is true, otherwise no callers. Those APIs do not exist in p0; no
mock command or passing placeholder stands in for them. Cross-file preservation
assertions are retained in TestChangedViewCalls; node/file cases run all query,
keyword, rag and CLI find assertions. Cross-file cases now also run. Production
sync activation and migration of old full branch scopes belongs to p3-advance.

Run: go test -race -count=1 ./internal/e2e/... ./internal/graph/...
