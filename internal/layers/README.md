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
`internal/daemon/layers.Cache` bounds cached indexes (default 512); each
request must call it inside the graph store's `Snapshot`. It reads metadata
in that snapshot and reuses an index only at the same generation. An older
snapshot can reconstruct its older index without overwriting the newer cached
generation. `Stack` orders dirty, committed, then the named materialized main
scope; tombstones are returned as entries, not mistaken for absent paths.

These are APIs for later sync/read wiring. Masking all graph reads, read-time
edge resolution, main-advance pinning, scope migration and lifecycle GC belong
to their separate activities; existing e2e skips are unchanged. Callers must
retain parse artifacts while manifests or request snapshots reference them.

Run `go test -race -count=1 -v ./internal/layers/...` for cache-hit parser-call
assertions and timings of 140/1800-path diff, publication and index builds.
