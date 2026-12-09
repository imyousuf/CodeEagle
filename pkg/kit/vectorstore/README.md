# Incremental vectors

`ReconcileChanges(ctx, nodes, removedIDs, limit)` touches the supplied nodes and
known removals only. It does not query the whole graph. Unchanged embedded text
does not consume the limit or call the provider. `Reconcile` / `PruneMissing`
are full-scan maintenance operations for callers without a deletion journal.

`IndexNode` and `IndexNodes` require the graph to contain the current node first.
They capture text, embed bounded batches outside the store mutex, then check the
graph text and request generation before publishing. A failed embedding keeps
old vectors, and an obsolete response cannot overwrite a newer publication.
Readers can use the index while embedding is in flight. `Save` exports HNSW only
when the index changed; provider-cache writes are already durable and do not
require an export. Read-only stores reject mutations before calling a model.

Optional persistence interfaces add point hash/chunk reads (`PointPersistence`),
atomic per-node replacement (`NodeReplacer`), and durable vector reuse
(`EmbeddingCache`). Memory persistence implements all three. An older custom
Persistence continues working through the original methods, including the
original per-node FNV hashes and chunk encoding. Concurrent reads/publications
are protected by the store mutex; provider calls never run under it.

The additive cache key is `emb NUL model NUL dimensions NUL SHA256(chunk text)`.
The model component is a JSON array of provider name, model name and embedding
instruction fingerprint. Values are JSON float32 arrays. Cache entries survive
deletion and index rebuilds, and changing provider/model/dimensions/instructions
cannot reuse another configuration's vector. CodeEagle keeps these entries in
the existing vec.db; legacy chunk/text/meta records keep their encoding. Its
format golden quotes new cache keys to render NUL separators visibly.

CodeEagle's CLI currently derives changed nodes from `ChangedFiles()` and uses a
small `reconcileRemoved` full-scan fallback because the indexer does not expose
removed node IDs yet. That fallback also discovers newly linked/shared nodes.
It preserves deletion-only correctness and the total backfill budget. Once a
change journal supplies all changes/removals, this boundary can move full scans
to background maintenance without changing the incremental API.

## Layer segments

`PrepareSegment` builds an immutable exact segment from cached embeddings. A
node with any absent or invalid chunk remains pending. It never calls a model.
`FillLayerCache` fills those misses in the background with a node budget, reuses
identical chunk text, and coalesces concurrent layer fills without blocking
queries. It writes no main chunks, hashes, metadata or HNSW nodes.

`SearchLayered` embeds the query once and merges exact layer scores with main's
HNSW candidates. Its caller supplies top-down path ownership (including
tombstones) and a snapshot graph for final text-hash validation. Main paths are
masked before node hydration. Fetch doubles up to 32 times the requested count,
with an absolute ceiling of 4,096; `LayerSearchStats.Exhausted` reports an
incomplete search. This path never falls back to scanning or rebuilding all of
main. Unlayered search retains its existing scoring and format.

Optional `MetadataPersistence` loads additive chunk path/text-hash metadata
beside HNSW. `MetadataBackfiller` upgrades legacy entries in batches of at most
256, guarded by the stored text hash. CodeEagle stores these sidecars under
`cm NUL nodeID NUL chunkIndex`, in the same transaction as node replacement.
Legacy chunk JSON and vec.idx bytes are unchanged. Without sidecars, candidate
validation uses the snapshot graph and recorded node hash conservatively.
