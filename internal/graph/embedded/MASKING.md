# Read-view semantics

User graph reads detect manifests in the ordered read scopes inside their
Badger snapshot. A manifest replaces all materialized rows of that scope.
Views with no manifests retain the pinned legacy search/filter semantics;
production migration to manifests is handled by p3-advance.
Its paths mask lower-scope nodes and owned edges, including paths with deleted
entries. Filtering, predicates and prefix limits apply only after visibility.
GetNode, QueryNodes, GetEdges, GetNeighbors, ResolvePrefix and Stats share this
rule. Edges whose source or target is absent are hidden. Legacy ownerless edges
derive their owner from the physical source node. Layer-local parser edges are
visible. Cross-file edges are resolved by the same resolver used to materialize
main: visible layer source files plus unmasked main files whose persisted
references name a layer symbol. The resolver sees snapshot-aware file and
symbol lookups and replays persisted references even when linking cleared a
node's mutable properties. It never writes graph rows.

The database owner's layer runtime caches the resulting adjacency index by the
ordered scope generations, including main, read inside the request snapshot.
Concurrent misses for a view coalesce; cached GetEdges/GetNeighbors calls use
adjacency lookup rather than resolving the layer again. The cache retains at
most 128 generation/view entries and evicts arbitrarily at capacity; eviction
only costs a rebuild. Old snapshots cannot reuse newer results. Returned edges
are copies. Physical foreground edges for re-resolved owners are replaced by
the resolved result, while other unmasked edges retain the endpoint checks.

Pathless derived code nodes come from materialized scopes and are tagged
`approximate=true` in a layered view. Shared meetings/relations are not tagged.
Tags and caller mutations never modify persisted nodes or immutable indexes.

Direct configured opens include the caller's published dirty scope above its
committed scope. Low-level constructors/View accept explicit ordered scopes.
No production sync activation or branch migration is performed here.

Dependency APIs (SymbolsNamed, ReferencesTo, DefinedSymbols, FileReferences,
OwnedEdges) remain explicitly write-scope-only for linker use. For a manifest
scope they read the parser artifact instead of stale materialized keys. Search
hydrates each candidate through the full view and checks its source scope.

Export, prune, migrate and rescope are administrative operations over physical
data, not view projections. Their transaction scans remain unmasked; they do
not export a synthesized layered graph. Global face/person/image storage and
scope discovery also retain their administrative/global semantics. Layer
lifecycle/GC and administrative manifest migration belong to p3-advance.
`PhysicalView` explicitly provides unmasked graph-row reads for administrative
inspection; layer storage tests use it to verify no materialized layer rows.
Logical retirement is an exception to physical reads and export: once the
retirement marker publishes with a manifest and migration ledger, the legacy
rows are deleted from every new view. Old snapshots retain their old rows.
Oversized retirements leave physical deletion to bounded background batches;
the durable cursor resumes on worker startup without another save. The marker
remains after cleanup so expiry cannot resurrect legacy rows.
ListBranches includes manifest scopes as well as physical graph scopes.

Search uses a snapshot and scans visible nodes for layered keyword candidates.
Main vectors for manifest-owned paths are suppressed; unmasked hits must still
match the visible node's embeddable text. Layer nodes enter through keywords
until the later layer-vector work. Full persistent vector hash validation is
not added to the vector storage format by this read-path activity.
