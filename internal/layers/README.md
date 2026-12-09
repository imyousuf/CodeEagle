# Sparse layer storage

Create one `BranchStore.LayerStorage()` adapter per owner or direct command,
then share its `Cache()` and a `layers.NewStore(adapter)` among builders and
the daemon layer cache. The adapter borrows the graph DB; it opens no handle.

`Builder.Committed` resolves base/head refs to immutable commit IDs, uses
`gitutil.RawDiff`, and uses the landed `parsecache.ParseBlob` API. Cache hits
read no blobs and invoke no parser. Renames mask the old path and add the new
one; deletions are tombstones. Gitlinks and unsupported paths mask any old
content without materializing symbols. `Select` supplies the actual parser,
parser identity/version and configuration hash. Use `parsecache.HashConfig`
for that fingerprint. `PathPrefix`, when needed, is the configured stable
repository prefix, never the worktree basename.

`Builder.Dirty` discovers staged, unstaged and untracked changes, reads current
checkout bytes, and uses their SHA-256 digest as the blob component of the
same parse-cache key. Deleted files are tombstones, and so are non-regular dirty
paths (symlinks, submodule directories), which have no content to parse; no
manifest is published on a failed build. Each build reads the working tree
file by file, not as an atomic filesystem snapshot.

Build first, then call `Store.Replace(ctx, manifest, expectedGeneration)`.
Generation zero creates a layer; stale writers get `ErrGeneration`. The full
replacement, metadata and graph scope-generation bump publish in one store
transaction. Oversized transactions fail atomically, without chunking a
manifest. A builder failure may leave reusable cache artifacts but cannot
partially change a published layer.

Manifest keys are `m NUL scope NUL path`; metadata keys are
`lm NUL scope NUL`. Values use gob to preserve arbitrary Git filename bytes.
Metadata records repository identity, base/head commits and a monotonic
manifest generation. Scope names reject colons/NUL. There are no layer graph
nodes, edges or graph index keys. Artifacts remain in the shared `pc` family.

`BuildIndex` loads manifest artifacts into private node/type, symbol,
reference, token and local-edge maps. Accessors return independent copies.
Shared parser entities (directories, packages, date hierarchies, topics and
services) retain all source-file contributions. Within a layer, lexical source
path order selects the canonical value; masking selects the first surviving
contribution, so removing one document cannot remove a directory still emitted
by another. Incompatible types or symbol identities under the same ID remain
errors. Main stores these contributions under NUL-separated `sn`/`sf` keys and
shared structural edges under `se`/`ef`, publishing the canonical graph values
in the same transaction. Layer artifacts need no extra persisted graph rows.
`internal/daemon/layers.Cache` bounds cached indexes (default 512); each
request must call it inside the graph store's `Snapshot`. It reads metadata
in that snapshot and reuses an index only at the same generation. An older
snapshot can reconstruct its older index without overwriting the newer cached
generation. `Stack` orders dirty, committed, then the named materialized main
scope; tombstones are returned as entries, not mistaken for absent paths.

Production git sync publishes committed main through one batch of nodes, scoped
links and blob inventory. Before main advances, layers directly above main pin
its old blobs. Dirty layers above a committed parent inherit that parent's pins;
their ParentScope changes atomically with checkout changes. Oversized main
batches publish journaled chunks and expose a persisted publishing marker until
recovery completes. Non-git directories retain their default-scope sync path.

Shared branch scopes contain repository partitions, with identity on each file
and per-repository base/head/lifecycle metadata. ReplaceRepository changes only
that partition. Inventories record the configured graph-path prefix; changing
configuration cardinality rebuilds stale prefixes instead of silently changing
the documented node-ID convention. Legacy single-repository manifests still read.

Legacy physical scopes retire in the manifest/ledger transaction. Oversized
retirement leaves physical rows behind a permanent logical deletion marker;
background cleanup deletes bounded batches and resumes its cursor after restart.
Unknown repository ownership remains an explicit pending path hint. Lazy reads
rebuild missing partitions before their request snapshot.

Background maintenance expires inactive partitions after 14 days, retaining
parents of live dirty layers. Bounded cache GC marks main inventories and live
manifests, checks roots again per deletion transaction, and never runs during
code preparation. Snapshot-bound parse-cache reads retain old artifacts after
current-state GC. Layered search suppresses masked main vectors and checks the
persisted embedding text hash; keyword and graph serve layer nodes meanwhile.

Run `go test -race -count=1 -v ./internal/layers/...` for cache-hit parser-call
assertions and timings of 140/1800-path diff, publication and index builds.
