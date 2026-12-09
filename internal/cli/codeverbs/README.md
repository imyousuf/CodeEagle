# Code verb extension point

`Register(Verb{Name, Op, CLI, MCP, Handle})` is the one registration point.
The parent CLI attaches `Commands`, MCP attaches `Tools`, and the daemon's
default operation dispatch calls `Handle`. Its default response stamping adds
view, generation and pending-embedding counts. Later verbs can add files here
without editing the daemon switches or MCP registration again.

Handlers receive a graph store scoped to the caller's view, within a snapshot.
They must not close or mutate the borrowed store. `WithView` supplies the source
roots and explicit branch selection. A normal call reads the active dirty view;
`--branch` reads the named committed view. The direct fallback obtains the same
owner lease and snapshot boundary, including lazy preparation and `--fresh`.

Core verbs are `def`, `outline`, `explain`, `pkg`, and `tests`. They accept
comma-separated names, `--in`, `--limit`, `--budget`, `--fresh`, and `--json`;
`def --body` includes a body only for an unambiguous match. Up to 80 body lines
are returned in full, otherwise the first and last 40 with an omitted count.
Source bytes must match the indexed file hash; a mismatch asks for `--fresh`
instead of returning text from a different version. Missing targets return an
empty structured entry, never an arbitrary fuzzy match.

`tests` combines incoming Tests edges, test callers, and conservative name/file
conventions. Name-derived candidates are labelled `name/low`; they are not
presented as resolved calls. `explain` keeps ambiguous definitions separate and
does not merge relationships across candidates. Its callers section reports the
full count and the first five in stable path/line order.

`pkg` chooses the summary owner for each (directory, package name), otherwise
the lowest path/ID. Stored cards remain reachable; directories without one get
a read-time `BuildPackageCard`. Changed visible facts refresh the returned card
without writing graph state. Model summaries are marked stale when their body
or surface digests no longer match. Identically named packages in different
directories and Go external-test packages remain distinct.

Text is an `internal/answer.Document`; JSON keeps the structured result. No node
IDs appear in text. File inventories include omitted results, so budget/limit
truncation cannot hide a returned file from retrieval scoring. The title, path
inventory, and explicit omitted-line hint are a minimum output size and can
exceed a deliberately tiny budget. O1's symbol renderer and goldens are unchanged.

The five text goldens use the real synthrepo/parser/index/view pipeline. The
branch-view e2es cover normal and explicit branch reads, JSON envelopes, and
Package-query dedupe. Unit tests cover ambiguity, long-body head/tail, source
drift, card fallback/freshness, name-only tests, and file retention under budgets.
