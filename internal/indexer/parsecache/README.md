# Parse artifacts for layers

This package is a storage/plumbing API for the Phase 3 layer builder. Existing
RunSync/indexContent wiring is unchanged in this activity's scope.

Create one `Cache` with `New(db)` using the daemon's existing Badger handle.
The caller owns the handle and its lifecycle; no second database, lock or
background worker is created. Concurrent misses on that Cache coalesce by key;
parsing happens outside locks/transactions. Each result is decoded separately,
so graph linking or callers cannot mutate the stored parser evidence.

Keys are `pc NUL repoID NUL parserVersion NUL configHash NUL path NUL blob NUL`.
All components are required and reject NUL. ParserVersion must identify the
parser and its revision, e.g. `go/v1`; bump it when extraction/token semantics
change. `HashConfig` fingerprints JSON-serializable parser inputs canonically.
Use the same stable graph path passed to the parser, never a worktree basename.
Blob is the full Git OID for committed input, or a content digest for dirty
input. The low-level API trusts the caller's association of digest and input.

`ParseBlob(ctx, key, parser, reader)` first checks the cache. Only a miss reads
the committed blob by OID and invokes the parser. `gitutil.NewBlobReader`
satisfies its reader interface. `Parse` accepts bytes already read (e.g. dirty
content). `GetOrParse` supports richer extraction callbacks. Parser failures,
cancellation and failed writes are never cached. Waiters can cancel without
canceling another caller's parse; a canceled leader returns an error and its
waiters can retry. Use a single shared Cache instance for miss coalescing.

Entries retain raw parser nodes, local edges, reference/symbol bindings, and
sorted unique tokens per node (name, qualified name, signature, doc comment and
text property). Reference/symbol extraction matches the current persisted
file-index property/type rules. Parser-local edges must have both endpoints in
the parse result; materialized linker edges do not belong here. No timestamps,
model enrichment, scope-specific writes or linker mutations are added.

Values have a `PC` + version-byte header (currently 2), followed by a Go gob
Entry. This preserves raw Git filename and string bytes, including non-UTF8.
Changing the wire format requires a version change; unsupported/corrupt records
return errors. Normal Badger value/transaction limits apply; writes are atomic.
No existing graph/vector format or golden is changed.

PC1 entries remain readable for pinned snapshots. `GetOrParse` regenerates
legacy Go entries, while Python/TS and other PC1 languages remain cache hits.
Go uses `go/classified-v2`; language-specific identities live in
`parser.ClassifiedVersion`. Manifest freshness tracks those identities without
changing unrelated files' configuration hashes. Go references additionally
preserve callee line/column, qualifier, qualifier kind, import path and receiver
type in bindings. File replacements carry references as a separate sidecar,
published in the same transaction as the nodes/edges into reference indexes.
Graph nodes and their JSON/embedding text carry no call-site metadata.
Binding kinds `call` and `reference` distinguish invocations from values/types.

Git plumbing: `RawDiff(ctx, repo, base, head)` resolves revisions to trees and
runs `git diff --raw -z --no-abbrev`. It returns full old/new OIDs, modes,
status/similarity and both rename paths. Zero OIDs/modes mark missing sides;
160000 gitlinks refer to commits rather than blobs. Paths are never trimmed.
The reader uses one reusable `cat-file --batch`, supports streaming `ReadTo`
for large blobs, consumes binary frames by exact byte count, and drains nonblob
frames before returning ErrNotBlob. Missing objects do not poison the stream.
An active-read cancellation or I/O/writer/protocol failure closes the reader;
create another reader to continue. Close interrupts Git I/O and reaps it, but a
caller-supplied blocking destination writer must itself be released/canceled.
Git replacement objects and external diff/text conversion are disabled, so
local configuration cannot change the bytes associated with a cache OID.
