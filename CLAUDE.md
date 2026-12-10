# CodeEagle

## Project Vision

CodeEagle is a CLI tool that watches codebases (monorepos, multi-repo setups, or combinations), builds a **knowledge graph** of source code and code-related documentation, and exposes **non-coding AI agents** for planning, designing, and code review — all grounded in deep codebase understanding.

## Goals

### 1. Codebase Indexing & Knowledge Graph

Build and maintain a rich knowledge graph that captures:

**Source Code Entities**
- Repositories, services/modules, packages
- Files (source, config, infra-as-code, CI/CD workflows)
- Functions, methods, classes, structs, types, interfaces, enums
- Constants, exported variables
- API endpoints (REST routes, gRPC services, GraphQL schemas)
- Database models, schema migrations
- Dependencies (go.mod, package.json, pyproject.toml, requirements.txt, pom.xml, build.gradle)

**Documentation Entities**
- READMEs, tech specs, design docs, ADRs; a markdown section carries its own
  text, heading path, ordinal and content hash, so it can be embedded, quoted
  and noticed when it changes
- Office documents: DOCX, PPTX, XLSX (text extracted from ZIP/XML, pure Go stdlib)
- OpenDocument files: ODT, ODS, ODP (text extracted from content.xml)
- PDF files (pure Go via `github.com/dslipak/pdf`, BSD-3, by default;
  poppler via `-tags poppler` where the system library is present, which
  `make build` detects and is ~50x faster on a long document)
- Prose documents other than markdown (PDF, DOCX, PPTX, ODT, ODP, plain text)
  keep their text in section nodes: pages (short ones merged), slides, or
  runs of paragraphs. The file's own node keeps its summary, for search
- Chat logs (assistant histories and sessions, ChatGPT, Slack and Teams
  exports, conversations pasted into text or a PDF), sectioned by day
- Images: PNG, JPG, GIF, WebP, BMP, TIFF (descriptions queued; run `queue run` when a provider is available)
- Inline doc comments (godoc, JSDoc, Python docstrings)
- Architecture diagrams (reference/link tracking)
- CLAUDE.md and similar development guideline files

**Meeting Transcript Entities**
- Meetings (diarized recordings), with LLM-generated titles and summaries
- Speakers (per-recording diarization labels), resolved to Person nodes
- Topic segments — spans of a meeting about one subject, each summarized from
  that subject's point of view
- Decisions, with rationale and a verbatim supporting quote
- Action items / follow-ups, with owner and due date

**Relation Entities** (see §4d)
- One relation per document that meetings discussed: the decision model's
  verdict on every meeting proposed for it, accepted or not; evidence anchored
  to its source (a section, or a span of what was said); and a brief of where
  the document stands, every line carrying a verified quote

**Relationships**
- `CONTAINS` — repo -> service -> package -> file -> symbol
- `IMPORTS` / `DEPENDS_ON` — inter-package, inter-service, external deps
- `CALLS` — function call graph (intra-service)
- `IMPLEMENTS` — struct -> interface, class -> abstract class
- `EXPOSES` — service -> API endpoint
- `CONSUMES` — service -> external API / other service endpoint
- `DOCUMENTS` — doc file -> code entity
- `TESTS` — test file/function -> source file/function
- `MIGRATES` — migration -> database schema
- `CONFIGURES` — config file -> service/deployment
- `HAS_TOPIC` — document -> extracted topic (via LLM)
- `APPEARS_IN` — person -> image
- `UPDATED_ON` — file -> date node (Year/Month/Date hierarchy)
- `DUPLICATE_OF` — file -> canonical file with identical content (same content_hash + mime_type)
- `SYM_LINK` — symlink file -> resolved target file
- `ATTENDED` — person -> meeting
- `IDENTIFIED_AS` — speaker -> person (carries confidence, evidence, method)
- `ASSIGNED_TO` — action item -> person
- `RAISED_BY` — decision/action item -> person
- `MENTIONS` — meeting/topic segment -> code entity or person
- `FOLLOWS_UP` — action item -> decision; recurring meeting -> its previous instance
  (inferred from the participant set, which recurs more reliably than a title)
- `RELATED_TO` — topic <-> topic, undirected, carrying the decision model's
  probability that the two are about one thing; every judged pair is stored
- `ABOUT` — relation -> the document it is about
- `DISCUSSED_IN` — relation -> a meeting judged to discuss the document,
  carrying the decision model's probability

**Code Quality Metrics** (attached to graph nodes)
- Cyclomatic complexity per function
- Lines of code per file/package/service
- Test coverage percentage
- Linting issue counts (by severity)
- Dependency freshness / known vulnerabilities
- TODO/FIXME/HACK counts

### 2. File Watching & Incremental Updates

- Watch configured repositories for file changes using filesystem events
- Incrementally update the knowledge graph on change (not full rebuild)
- Support git-aware change detection (branch tracking, diff-based updates)
- Handle multi-language codebases: Go, Python, TypeScript, JavaScript, Java, Rust, C#, Ruby, HTML, Markdown, Makefile, Shell, Terraform, YAML, and extensible to others
- Respect `.gitignore` and configurable exclude patterns
- **Temporal tracking**: Every node records `UpdatedAt` (file modification time). Year/Month/Date nodes form a date hierarchy linked via `UpdatedOn` edges, enabling queries like "files modified in March 2024"
- **Smart sync for non-git directories**: Skips unchanged files by comparing file mtime against DB's `UpdatedAt`, avoiding brute-force re-indexing
- **Auto-backpop**: On first sync after upgrade, automatically populates `UpdatedAt` for existing nodes from file mtimes
- **Crash-resilient sync state**: Sync state is saved periodically (every 10 files) during directory walks to minimize progress loss on interruption

### 3. CLI Interface

```
codeeagle init [--interactive|-i]       # Initialize project config
codeeagle config                        # View current configuration
codeeagle config edit                    # Edit configuration interactively
codeeagle sync [--full]                 # Sync knowledge graph (incremental or full)
codeeagle index export --to URL [--keep N] # Publish main-only snapshots to gs/s3/file
codeeagle index pull --from URL [--commit C] [--force] # Verify, install, incrementally sync
codeeagle summarize [--package P] [--force] # On-demand service summaries, default branch only
codeeagle link [--llm]                  # Deterministic links; --llm opts into default-branch model work
codeeagle queue run                    # Process queued document/image models on the default branch
codeeagle watch                         # Start watching and building/updating the knowledge graph
codeeagle worker [--once|--list]        # Watch every registered project and sync the one that changed
codeeagle worker --project NAME         # ...limited to one project
codeeagle worker --hot-window D --scan-interval D --max-watches N   # watch only directories in use
codeeagle service install [--dry-run]   # Run the worker at login (systemd user unit / launchd agent)
codeeagle service status                # Is it installed, is it running
codeeagle service uninstall             # Stop it and remove it
codeeagle status                        # Show indexing status, graph stats

codeeagle agent plan <query>            # Ask the planning agent a question
codeeagle agent design <query>          # Ask the design agent a question
codeeagle agent review <query>          # Ask the code review agent a question
codeeagle agent review --diff <ref>     # Review changes in a git diff/PR

codeeagle query [--type T] [--name N]   # Query the knowledge graph
codeeagle query symbols --file <path>   # List symbols in a file
codeeagle query interface --name <name> # Show interface and implementors
codeeagle query edges --node <name-or-id> [--node-type T]  # Show relationships for a node
codeeagle query unused [--type T]       # Find potentially unused functions/methods
codeeagle query coverage [--level L]    # Show test coverage by file or function
codeeagle query duplicates [--json]     # Find duplicate files by content hash

codeeagle rag <query>                   # Semantic search over the knowledge graph
codeeagle backpop [--all]               # Run linker phases on existing graph
codeeagle prune --path <dir> [--dry-run] # Rebuild the graph without a directory indexed by mistake
codeeagle metrics [service|file|func]   # Show code quality metrics
codeeagle mcp serve [--tools all|verbs] # Start MCP server (stdio transport)

codeeagle find <words>                  # Documents and meetings about something: one line
                                        # each, with an ID for brief or show
codeeagle brief <id|path|words> [--since T] [--budget N] [--json]  # Where a document
                                        # stands: a cited brief shaped by its type, dated
                                        # decisions, linked documents, freshness flags
codeeagle show <id> [--from N]          # Expand a citation: the section as it is now, or
                                        # the turns around a quote; never a whole file
codeeagle relations [--plan] [--doc P] [--meeting ID] [--limit N] [--briefs-only] [--reset]
                                        # Discover which meetings discussed which documents
codeeagle relations --docs [--limit-docs N]   # ...and how documents relate to each other
codeeagle relations --plan --sample-out-docs DIR | --measure-docs FILE
                                        # Label a sample of document pairs; measure the gates
codeeagle relations --redecide-docs     # Apply changed gates to stored verdicts, at no cost

codeeagle faces scan [dirs...]         # Detect, cluster, and assign faces in images
codeeagle faces clusters               # View face clusters
codeeagle faces label <id> <name>      # Assign person name to a cluster
codeeagle faces search <query>         # Search by person or image
codeeagle faces merge <ids...>         # Merge face clusters
codeeagle faces split <id> [...]       # Split a face cluster
codeeagle faces unlabeled              # Show unassigned clusters
codeeagle faces suggest                # Auto-suggest face assignments
codeeagle faces person [...]           # Person CRUD (add, list, edit, delete)

codeeagle meetings sync [--dry-run] [--limit N] [--force]   # Index transcripts
codeeagle meetings watch [--interval D] [--settle D]       # Index new recordings live
codeeagle meetings search <words> [--person P] [--since DATE] [--only KIND] [--no-rerank]
                                        # What was said about something, by whom, when:
                                        # per meeting, the matching topics, segments,
                                        # decisions with quotes, and follow-ups; ordered
                                        # by the decision model when jev_api_key is set
codeeagle meetings list [--person P] [--since DATE]        # List meetings
codeeagle meetings show <id-or-prefix-or-title>            # Participants, topics, decisions, follow-ups
codeeagle meetings people               # People, speaking time, follow-up counts
codeeagle meetings topics [words] [--themes]   # Topics (filtered by words), or the hierarchy
codeeagle meetings taxonomy [--rebuild] [--depth N]   # Group topics into concepts
codeeagle meetings relate [--dry-run] [--limit N]     # Judge which topics are about one thing
codeeagle meetings search <words> [--breadth B]       # What was said about X, by whom, when
codeeagle meetings migrate --from <branch>            # Move an older corpus into scope
codeeagle meetings migrate --from-db <path>           # ...or out of another database
codeeagle meetings actions [--person P] [--unassigned]     # Follow-ups
codeeagle meetings identify             # Review unidentified speakers
codeeagle meetings label <label> <name> --meeting <id>     # Assign by hand

codeeagle version                       # Print version, commit, build date
codeeagle update [--check] [--force]    # Check for and install updates
```

### 4. Non-Coding AI Agents

All agents are grounded in the knowledge graph — they do NOT modify code, they advise.

**Planning Agent**
- Impact analysis: "What would be affected if I change X?"
- Dependency mapping: "What depends on service Y?"
- Scope estimation: "What files/services does feature Z touch?"
- Change risk assessment based on complexity and test coverage

**Design Agent**
- Architecture pattern recognition: "How is auth handled across services?"
- API design review: "Is this new endpoint consistent with existing patterns?"
- Suggest patterns based on what the codebase already uses
- Cross-service consistency checks

**Code Review Agent**
- Review diffs against codebase conventions and patterns
- Flag deviations from established patterns
- Identify missing tests for changed code paths
- Highlight complexity hotspots in modified code
- Security pattern checks (auth, input validation, secrets)

### 4a. Transcript Formats

Meetings are recorded by whatever tool the participants used, so indexing reads
several layouts through one `transcript.Format` interface: the local recorder's
diarized `session.json`, WebVTT, SRT, and the Word document Teams exports for a
meeting recording. Discovery walks for any of them, so loose downloads and
per-session directories both work.

The distinction that matters is whether the file names its speakers. A local
recording hears distinct voices and calls them "Person 1"; a conferencing
platform knows who was in the call. Where names are present the identification
pass is skipped entirely — it would cost a model call to produce a worse answer
than the file already contains — and those identities are marked as resolved by
the transcript. The speaking-time threshold is also dropped for them, since it
exists to filter diarization debris that a named transcript does not have.

### 4b. Meeting Transcript Understanding

Transcripts arrive diarized but anonymous: voices are labelled "Person 1",
"Person 2", and those labels are meaningful only within one recording.
Resolving them is most of the work, and it rests on three signals:

1. **The microphone anchor.** Mic audio is by construction whoever made the
   recording. This is structural, costs no model call, and cannot be wrong.
   In the reference corpus it holds without exception and covers half of all
   speech.
2. **Directional name evidence, computed deterministically.** People say each
   other's names constantly, and each usage points somewhere: "Kevin, what do
   you think?" names the next speaker, "Thanks, Kevin" the previous one, "this
   is Saki" the speaker themselves. Resolving direction against turn order
   yields weighted votes for specific labels. This is done without a model — it
   is free, reproducible, and a small model asked to track twenty anonymous
   labels across an hour of talk loses the thread.
3. **A model adjudicates what is left**, given those votes and the transcript.
   Its job is the narrow one it is good at: judging which candidates are real
   and breaking ties.

Design constraints that came out of measuring the real corpus:

- **Most speaker labels are noise.** 85% carry under five seconds of speech —
  diarization hands a fresh label to every "mm-hmm" — while the eight busiest
  labels in a meeting hold over 99% of what was said. Participants are
  therefore separated from debris by speaking time before anything else
  happens, or the graph fills with thousands of phantom people.
- **Transcription mangles names.** One person appears as both "Imran" and
  "Imron"; honorifics get absorbed ("Rupak bhai" becomes "Rupad Bai"). Matching
  tolerates those edits, but refuses to merge names that merely look alike:
  conflating two people silently misattributes one person's words, which is
  worse than recording one person under two spellings.
- **Unidentified is a valid answer.** A wrong name is worse than no name, so
  the model is instructed to return nothing when evidence is thin, and
  `meetings identify` lists what remains for a human.
- **Claims are checkable.** Every decision and follow-up carries a verbatim
  quote, and whether that quote is really in the transcript is recorded on the
  node. The CLI and agent tools flag the ones that fail.
- **A flat topic vocabulary never converges.** Each meeting names its subject in
  its own words, so labels almost never collide and `HasTopic` indexes nothing.
  Merging the labels is the wrong fix: it fuses distinct discussions. Instead the
  phrases stay as leaves under the concept they are facets of, and each meeting
  is shown the current hierarchy so it can place its topics inside it. Structure
  therefore forms while indexing, not only in a bulk rebuild.
- **More hierarchy is not better hierarchy.** Two rounds of grouping produced
  concepts worth searching by; a third, chasing a tidy top level, mis-filed them
  while still reading plausibly. Depth is a choice, defaulting to two.
- **Commonality lives on edges, never in merged nodes.** 85% of topic labels
  are used by one meeting, and a tree gives each label one parent, so "AGI
  feasibility debate" cannot be both a facet of AI strategy and adjacent to
  recursive self-improvement. Every label stays distinct; a `RelatedTo` edge
  between two carries a decision model's probability that a meeting filed
  under either is worth showing to someone asking about the other, and search
  follows those edges as far as `--breadth` allows, discounting each hop so a
  seed always outranks a neighbour. Measured over 91 hand-labelled pairs:
  embedding cosine alone cannot decide (AUC 0.77, no cut better than
  precision 0.83 at recall 0.50); a six-way relation type from the judge
  named the labelled relation half the time and confused sibling with
  co-occurring both ways; a yes/no "related" probability from the same judge
  reached AUC 0.92 and put no unrelated pair above 0.56, so 0.6 admits only
  related pairs. Edges are therefore weighted, not typed, and direction is not
  asked. Label embeddings alone miss the AGI cluster entirely — its labels sit
  at cosine 0.60-0.64 while each one's nearest ten sit above 0.70 — so pairs
  are proposed by four signals (nearest labels, nearest segment summaries,
  same meeting, same parent when the family has at most thirty members) and
  every proposal is judged, with the verdict stored either way so no pair is
  asked about twice. Over the whole corpus that was 31,700 pairs for about
  $0.75, and it connected the cluster: feasibility ~ alignment 0.65 (found
  by what was said), alignment ~ recursive self-improvement 0.81 (same
  meeting). The four have a measured blind spot: 33,328 pairs were
  reachable only through a third related topic, and a judged sample put a
  fifth of them at the default gate — about as many related pairs again as
  the signals found. Search's second hop reaches them at query time; a
  closure generator that proposes them for judging is a follow-up, not
  part of this. The gate errs towards leaving a pair unlinked: roughly two
  related pairs in five fall below it, so an absent edge is not evidence of
  unrelatedness. Two rules keep expansion from dragging in junk, both
  measured: a search expands only from labels that covered the whole query,
  and a multi-hop path must keep its cumulative probability above the gate —
  without them "sticky board" reached 233 meetings through "HITL vs sticky
  notes" and hub topics; with them, 40 at wide and 2 at default.
- **Meetings are not branch-scoped.** They live outside the per-branch key scopes
  and are added as a fallback read, so they survive branch switches. A key
  carries its scope but not its type, so `meetings migrate` moves a scope whole
  — and since the meeting scope is read from every branch, moving a branch that
  also holds indexed code would relocate that code graph and leak it everywhere.
  Migration therefore refuses any scope containing code, and meetings belong in
  their own `graph.db_path`.
- **A speaker is one person.** Correcting an identification replaces the one it
  supersedes rather than adding to it: the attendance linker takes the first
  neighbour it finds, so two identifications mean one of them is silently
  ignored and both people are recorded as having attended.
- **A path is only an identity if it is unique.** Node IDs hash the path a file
  was recorded under, and a bare repository-relative path is not unique: two
  repositories both holding `cmd/main.go` produced one ID for two unrelated
  functions, so whichever was indexed second silently overwrote the first. A
  configuration with more than one repository therefore records the
  repository's name too, as non-git roots always have. A lone repository keeps
  the bare path — nothing can collide with it, and changing it would invalidate
  every ID already indexed. Adding a second repository to an existing
  configuration does change them, and there is no incremental path across that
  change: `--full` re-reads every file but never clears the scope, so the old
  bare-path nodes are orphaned rather than replaced and the same file appears
  twice. Delete the graph and re-index instead.
  Federation across separate databases needs more than this: repo-scoped types
  must be keyed on (source, id), while Person, Topic and the date hierarchy are
  global by design and key on id alone.
- **Loudness is not participation.** The substantive-speaker filter asks how
  much a voice spoke, never what it said, which correctly rejects diarization
  debris but admits a television: broadcast audio is loud, continuous and
  grammatical, so it clears the bar more easily than a quiet colleague does.
  With a decision model configured, such voices are screened out before
  identification — vetoed first by whether anything in the transcript answered
  them, since a television is never addressed and never replies. They keep
  their Speaker node so the recording is described honestly and a human can
  overrule the judgment, but they are never named, never linked and never
  counted as attendees. Eleven such labels in 1,572 across the reference
  corpus. A television in the *host's* room is invisible to this: the
  microphone is one undiarized label.
- **Refuse an ambiguous name.** Surnames only decide when both sides have one, so
  a bare first name matches every colleague who shares it. Resolution reports
  the ambiguity instead of choosing, and the speaker stays unidentified.
- **Judgment and writing are different jobs.** Choosing which of a few known
  people a voice belongs to is a bounded decision whose confidence is gated on;
  writing a summary is generation. Setting `transcripts.jev_api_key` routes only
  the first to a decision model (`pkg/kit/decide`, `pkg/jev`), which answers
  with a calibrated probability rather than a self-reported one. Titles,
  summaries, decisions and follow-ups stay with the language model. Measured
  over 70 real meetings the decision model is markedly more conservative, and
  most of its disagreements fall below the 0.70 gate and are therefore
  discarded — which is the threshold doing its job. There is no ground truth
  for the cases where the two differ, so it stays opt-in.
- **Compare surnames when both names have one.** Matching on given names alone
  was right for diarized transcripts, which offer nothing else, but against full
  names from a conferencing platform it merged distinct colleagues who happened
  to share a first name.
- **A file that is not a transcript is not a failure.** Scanning a folder of
  mixed downloads is normal; unrecognized files are counted and skipped.
- **A transcript is a document *and* a meeting.** `codeeagle sync` indexes it
  like any other file and marks it; `codeeagle meetings sync` reads that mark
  and additionally extracts the speakers, decisions and follow-ups. Letting
  either index claim it exclusively loses the other half — it is prose worth
  searching as well as a record of who said what — so a transcript committed
  beside the code it concerns needs no directory configured at all.

Enrichment runs as two passes: identity first, then content read with real
names substituted in. The order matters — "Person 3 will update the schema" is
not an assignable follow-up, while "Kevin will update the schema" is.

People identified in earlier meetings are fed back as known names for later
ones, so recordings are processed in the order the meetings happened.

### 4c. Watching Every Project On A Machine

`codeeagle worker` keeps every project registered in `~/.codeeagle.conf`
indexed, rather than asking for one `watch` per project. Three things decide
its shape:

- **One owner per database.** The worker loads each project's configuration
  with an explicit root and runs sync in-process, with panic recovery around
  jobs. It holds the graph and available vector handles for its lifetime.
  An exclusive flock on the canonical database's `daemon.lock` prevents two
  configurations from creating competing owners. Clients discover the owner's
  versioned Unix socket through the database's `daemon.json`; direct access
  requires acquiring the same lock. Shutdown drains requests, closes handles,
  then releases the lock. Query, rag, status, sync and public verbs use the
  socket while MCP graph tools use a read-only graph RPC adapter. Reads share
  one Badger transaction and report its publication generation. Per-view jobs
  coalesce for 300 ms; persisted job revisions govern `--fresh` and `wait`.
  Embeddings, models and relations use a separate background worker.
  A sync is visible file by file: ordinary files are atomic, while oversized
  files publish several atomic chunks, each with its own generation.
  Per-file parse failures are reported while successful files remain queryable;
  `--fresh` uses the incremental sync's working-tree discovery. Background
  vector jobs accumulate changed paths; full backfill/cleanup requires an
  explicit `sync --full`. Provider failures back off from 1 second to 10 minutes,
  with persisted failure diagnostics exposed in responses and status.
- **What is watched is the configured repositories, not the registry root.**
  A root may hold far more than it indexes — the home project's root is
  `~` while it indexes four directories under it — and two roots may nest.
  Watching repositories makes the nesting question disappear for the common
  case, and where trees genuinely overlap a change is attributed to the
  most specific project that indexes it. Syncing the outer project for an
  inner project's change would file the same file under the wrong graph.
- **A sync must not trigger itself.** Sync writes its BadgerDBs under the
  project's `.CodeEagle`, which for most projects sits inside a watched
  repository, so those writes would look like changes and start the next sync
  forever. The guard is on the path rather than on timing, because no quiet
  period distinguishes "the user saved a file" from "the sync is still
  flushing".

**Only directories in use hold a watch.** The operating system watches
directories, one watch per directory for as long as it is held, and watching
whole trees held about 1,300 on one machine, mostly on photo albums untouched
for years and on one folder per past meeting recording. A directory changed
within `--hot-window` (14 days) is watched; the rest are scanned every
`--scan-interval` (10 minutes) and watched again when a scan finds a change;
a watched directory quiet for the window is released; repository roots are
always watched, so a new recording folder is seen at once. Watches across
projects stay within a budget, a quarter of the system's limit; that machine
went to 153 watches. A directory the system refuses to watch no longer ends
the walk silently: it is counted and logged once.

Changes are coalesced: a project syncs once its own files have been quiet for
`--settle`, so a build or a checkout costs one sync rather than hundreds. A
change arriving *during* a sync is kept rather than folded into it, since the
running sync may already have walked past that file. Failures back off
exponentially so a broken project cannot spin, and `--concurrency` defaults to
one because a sync can saturate a GPU or spend money.

The worker runs in the foreground until interrupted, and lets a sync already in
flight finish rather than killing it halfway. `codeeagle service install` puts
it behind a systemd user unit or a launchd LaunchAgent so it starts at login.

**At login, not at boot.** A sync reads credentials from the login keyring --
config values like `$(keyring get ...)`. A service started before anyone logs
in has no unlocked keyring, and CodeEagle stops rather than continue with an
empty credential, so a boot-time service would fail on its first sync. Tying
the worker to the login session sidesteps that, at the cost of not running
while logged out -- which is the right trade for a machine someone uses.

**With the PATH it was installed from.** Starting at login does not give a
service the login shell's PATH. systemd starts default.target units before a
desktop session pushes its environment, a running process never sees that
environment change, and launchd agents get only the system directories. So
`keyring` in `~/.local/bin` exits 127 and every sync fails, even though the
same command works in a terminal. `service install` therefore writes the
installing shell's PATH into the unit or plist rather than depending on that
timing.

### 4d. Discovered Relations

A tech spec and the meetings that discussed it rarely link to each other, and
nothing says whether the spec is still what was agreed. `internal/relations`
discovers those links and keeps, on each, a brief of where the document
stands, so an agent can learn the current state of something in one call of
a few hundred tokens and expand a citation only when it needs to. The full
design and its measurements are in `docs/artifact-relations.md`.

- **Similarity proposes, the decision model decides.** Four signals propose
  document <-> meeting pairs (what was said near a section in meaning, the
  title said aloud, a shared identifier, a shared topic) and Jev answers one
  yes/no per pair, one pair per request (batched pairs moved each other's
  scores) over the stretch of the meeting that shares the document's words.
  On 160 labelled pairs: AUC 0.987; at the default gate of 0.8, precision
  0.89-0.96 and recall 0.89. There is no relation without a decision model.
- **Every document has a brief, shaped by its type**: spec, ADR, incident,
  meeting notes, notes, report, deck, chat, reference, decided from its path,
  headings and format at no cost, each with its own parts (an incident's root
  cause, a deck's claims, a chat's threads). Status and date are read from the
  document, never written by the model.
- **Documents link to each other**: references resolved deterministically,
  and judged kinds (changes, replaces, records, companion), one yes/no each.
  Calibrated on 136 pairs two blind labellers agreed on (kappa 0.86): related
  AUC 0.90; changes precision about 0.9 at 0.75. Replaces never cleared its
  gate, so revisions read as "changed by". A blind check of accepted links
  found every companion right and no direction reversed.
- **A dated decision ledger per document**, from the meetings that discussed
  it (by the judged stretch), dated lines in its own changelog, and decisions
  the writer finds, checked as settled or merely proposed; a chat's are dated
  by the day they were said. Entries are kept across rewrites.
- **PDFs, decks, word-processor files, plain text and chat logs are subjects
  too**: their text is kept in sections (pages, slides, days), so they can be
  quoted and related like markdown.
- **One relation per document, not per pair**, so a brief can say "the
  document says X; the latest of four meetings decided Y". Every verdict is
  kept, rejected ones included, keyed on what each side looked like when
  judged; no pair is asked twice while neither changes.
- **Relations live in their own scope**, `@relations`, beside `@meetings`, so
  re-indexing meetings never touches them and `--reset` is one scope delete.
- **Every line of a brief carries a quote, checked against the one snippet it
  cites**; a line whose quote is not there is dropped. A conflict is shown only
  if the decision model confirms the two statements contradict.
- **Freshness is computed when read, never stored**: a document edited after
  it was discussed, discussed after it was last edited, a brief not yet
  rewritten, a quote no longer present.
- **Each sync takes a bounded batch.** A scan ledger records what each
  document and meeting was last considered under; a sync considers what is new
  or changed, newest first, and waits for anything not yet embedded. The
  per-document and per-meeting caps keep the best few candidates; only the
  per-run cap defers work, and meetings and documents share it so neither
  starves the other.
- **Readers never hold the graph.** A read-only Badger handle takes a shared
  lock that keeps every writer out, so the MCP server opens the graph per tool
  call; a session kept open would otherwise stop the worker from ever
  refreshing a brief.
- **A CLI call starts from a snapshot.** The verbs save the library they read,
  marked with the database's state, and load the vector index only to search:
  a brief by ID takes 0.27 s, from 3.4 s.
- **A rewritten brief is embedded again.** The vector index keeps a hash of
  the text each node was embedded from, and reconcile re-embeds what changed;
  a graph that has had deletions is rebuilt before it is saved, because the
  HNSW library's Delete leaves links that load back as nil.

### 4e. The Reusable Core (pkg/kit)

The graph, vector search, hybrid ranking, judging, Markdown and document
extraction, topics and document relations live in `pkg/kit`, a module of its
own that another program can build on through interfaces it implements: its
own graph store, embedder, judge, topic provider or vector persistence.

- **CodeEagle configures the kit; it does not fork it.** Each moved package
  keeps a thin wrapper under `internal/` (embedding, vectorstore, search,
  parser/markdown, docs, generic, transcript, relations) that aliases the
  kit's types and passes CodeEagle's policy: which node types are embedded
  and how, the code-type boost, the Badger persistence, the Jev judge, the
  exact question wording and cards. The CLI did not change.
- **Proven unchanged, not argued unchanged.** Before anything moved, the
  behaviour was pinned by characterization tests: a conformance suite for
  `graph.Store` that the Badger store and the kit's in-memory store both
  pass, byte-level goldens of `vec.db` and `vec.idx`, of every Markdown node,
  of exact search scores, of the Jev requests each judge sends, of every
  search-breadth band, of extraction per format, and a black-box run of
  sync, rag, find, brief, show and status. The refactor passed them with
  only wiring changed.
- **The kit builds the way a consumer builds it.** `make modules-check` builds,
  vets and tests every nested module with `GOWORK=off CGO_ENABLED=0`, and
  fails on an import of application code or a cgo module; poppler stays in
  CodeEagle behind its tag, reached through a per-call hook.
- **Pinned without tags.** The application requires `pkg/kit` and `pkg/llm` at
  pseudo-versions of pushed commits, never through `replace` (which `go
  install …@latest` refuses); `scripts/check-module-pins.sh` fails when a pin
  is not in the history or the module changed since it, and the repository
  merges only with merge commits so pinned commits stay reachable. The
  procedure is in `pkg/kit/RELEASING.md`.
- **A judge is optional.** Every kit constructor accepts a nil judge: ranking
  keeps its hybrid order, and nothing that needs a judgment (a topic or
  document relation) is asserted without one.

### 5. Multi-Language Support

Language parsing and graph extraction:
- **Go** — AST via `go/ast`, `go/parser`; struct field type resolution for deeper call graphs
- **Python** — tree-sitter; Protocol detection (`typing.Protocol` -> NodeInterface)
- **TypeScript** — tree-sitter; test detection (`.test.ts`, `.spec.ts`)
- **JavaScript** — tree-sitter (separate grammar from TypeScript, covers CommonJS/ESM)
- **Java** — tree-sitter (classes, interfaces, annotations, packages, Maven/Gradle deps)
- **Rust** — tree-sitter; traits, impls, modules, test detection (`#[test]`, `test_` prefix)
- **C# / ASP.NET** — tree-sitter; attributes, route annotations (`[HttpGet]`, `[Route]`), test detection (`[Fact]`, `[Test]`)
- **Ruby / Rails** — tree-sitter; modules, Rails routes (`routes.rb`), controllers, test detection (`_spec.rb`, `_test.rb`)
- **HTML / Templates** — `golang.org/x/net/html`; component references, includes, template variables
- **Markdown** — line-based parsing (headings, links, code blocks, front matter); cross-reference links to source files and other docs
- **Makefile** — line-based parsing of targets, variables, includes, .PHONY declarations
- **Shell** (bash/sh) — tree-sitter bash grammar; functions, variables, exports, source imports, shebang detection
- **Terraform** (HCL) — tree-sitter HCL grammar; resources, data sources, modules, variables, outputs, providers, locals
- **YAML** — content-aware dialect detection for GitHub Actions workflows, Ansible playbooks/roles, and generic YAML configs
- **Manifest** — FilenameParser for `go.mod`, `package.json`, `pyproject.toml`, `requirements.txt`
- Extensible parser interface for adding new languages

### 6. Configuration

Any configuration value may reference the environment or a command, resolved
when the file is read: `${VAR}`, `${VAR:-fallback}`, `$(command)`, and `$$` for
a literal dollar. This is how a credential stays out of a file that gets
committed. A failing command is an error rather than an empty value, and
neither the value nor the command's output ever reaches an error message.

Project config lives in `.codeeagle.yaml` (or similar) at the project root:

```yaml
project:
  name: "opal-app"

repositories:
  - path: /home/user/projects/opal-app
    type: monorepo
  - path: /home/user/projects/shared-lib
    type: single
  - path: /home/user/Downloads
    type: single
    include: ["*.md", "*.html", "*.docx", "*.pdf"]   # only these files, at any depth

# Other indices to search alongside this one, for `query` and `rag`. Reads
# only; nothing is ever written outside the local index.
federate:
  - ~/.CodeEagle

watch:
  exclude:
    - "**/node_modules/**"
    - "**/.git/**"
    - "**/vendor/**"
    - "**/__pycache__/**"
    - "**/dist/**"
    - "**/build/**"

languages:
  - go
  - python
  - typescript
  - javascript
  - java
  - rust
  - csharp
  - ruby
  - html
  - markdown
  - makefile
  - shell
  - terraform
  - yaml

graph:
  storage: embedded  # embedded (BadgerDB)

agents:
  llm_provider: claude-cli  # claude-cli, anthropic, vertex-ai, baseten, ollama
  model: sonnet             # see docs/models.md for every identifier
  auto_link: true           # queue LLM linking after default-branch sync/watch; run link --llm
  auto_summarize: false     # optional package-summary background refresh
  summaries:
    calls_per_hour: 20
    daily_budget_usd: 2
    reserved_per_call_usd: 0.10 # charged before each attempt, including failures
    settle_seconds: 5
    debounce_minutes: 30
  # api_key: $(keyring get anthropic.com you@example.com)
  #                          # any provider; expanded like any other value.
  #                          # ANTHROPIC_API_KEY is still read when unset.
  # project: my-gcp-project  # for Vertex AI
  # location: us-central1    # for Vertex AI

transcripts:
  enabled: true
  sessions_dir: ~/.local/share/tomoe/sessions   # or a list, for several places
  owner: "Your Name"          # microphone audio is always this person
  owner_aliases: ["Yourname"] # spellings the transcriber produces
  provider: baseten           # baseten | ollama | anthropic | vertex-ai
  model: deepseek-ai/DeepSeek-V4.1-Flash
  baseten_api_key: $(keyring get baseten.co you@example.com)
  reasoning_effort: low       # low cuts cost without hurting identification
  max_tokens: 65536           # must be generous: reasoning is spent first
  min_confidence: 0.70
  jev_api_key: ${JEV_API_KEY}   # optional; adjudicate speakers with a decision model
  concurrency: 8
  roster: ["Kevin", "Mona"]   # optional, and markedly improves accuracy
  exclude_names: ["Acme"]     # terms that read like names in conversation

docs:
  # provider: ollama          # ollama | vertex-ai | baseten
  #                           # auto-detected if omitted (ollama -> vertex-ai -> disabled);
  #                           # baseten is never auto-detected, since it costs money
  # model: qwen3.5:9b         # model for topic extraction and image description
  # api_key: ...              # baseten only; falls back to transcripts.baseten_api_key
  # max_image_resolution: 1024
  # context_window: 120000
  # disable_thinking: false
  exclude_extensions:
    - ".lock"
    - ".min.js"
    - ".min.css"
    - ".map"
    - ".wasm"
    - ".pb.go"
  # markdown_sections: false  # heading-only sections, as before relations

relations:                    # runs when transcripts.jev_api_key is set
  # enabled: false            # turn it off; true cannot turn it on without the key
  gate: 0.8                   # measured: precision 0.86, recall ~0.7
  max_pairs_per_run: 200      # one sync judges at most this many pairs
  max_briefs_per_run: 10
  settle: 30m                 # a brief waits for its document to stop changing
  exclude: ["notes/private/**"]
  # auto_doc_links: false     # leave document <-> document pairs to `relations --docs`
  max_doc_pairs_per_run: 60
  # doc_gates: {related: 0.85, changes: 0.75, replaces: 0.95, records: 0.85}

vector:
  backfill_limit: 2000        # nodes one sync embeds while catching up

mcp:
  tools: all                  # all | verbs (only find, brief and show)
```

## Architecture

```
codeeagle/
├── cmd/codeeagle/          # CLI entry point
├── internal/
│   ├── agents/             # AI agents (planner, designer, reviewer, asker) + MCP query tools
│   ├── cli/                # Cobra command definitions (sync, watch, query, backpop, etc.)
│   ├── config/             # Configuration loading and validation (viper)
│   ├── gitutil/            # Git operations (branch detection, diffs)
│   ├── graph/embedded/     # The graph store: BadgerDB with secondary indexes, branch scopes, fallback reads
│   ├── indexer/            # Orchestrates parsing -> graph updates + LLM summarization
│   ├── docs/               # Topic extraction providers (Ollama, Vertex AI; Baseten from the kit), registry, Badger cache
│   ├── linker/             # Cross-service linker (14 phases: services, endpoints, API calls, deps, imports, implements, tests, calls, documents, meeting mentions, attendance, series, duplicates, symlinks)
│   ├── llm/                # LLM provider implementations (Anthropic, Vertex AI, Claude CLI)
│   ├── mcp/                # MCP server (JSON-RPC over stdio)
│   ├── metrics/            # Code quality metric calculators
│   ├── parser/             # Language parsers
│   │   ├── parser.go       # Parser + FilenameParser interfaces
│   │   ├── golang/         # Go parser (stdlib go/ast, struct field type resolution)
│   │   ├── python/         # Python parser (tree-sitter, Protocol detection)
│   │   ├── typescript/     # TypeScript parser (tree-sitter)
│   │   ├── javascript/     # JavaScript parser (tree-sitter)
│   │   ├── java/           # Java parser (tree-sitter)
│   │   ├── rust/           # Rust parser (tree-sitter)
│   │   ├── csharp/         # C# parser (tree-sitter, ASP.NET support)
│   │   ├── ruby/           # Ruby parser (tree-sitter, Rails support)
│   │   ├── html/           # HTML parser (golang.org/x/net/html)
│   │   ├── markdown/       # Markdown parser: pkg/kit/markdown behind the parser interface
│   │   ├── makefile/       # Makefile parser (line-based, FilenameParser)
│   │   ├── shell/          # Shell parser (tree-sitter bash)
│   │   ├── terraform/      # Terraform parser (tree-sitter HCL)
│   │   ├── yaml/           # YAML parser (GHA, Ansible, generic)
│   │   ├── generic/        # Generic fallback: raw text, image metadata, cached enrichment, directories,
│   │   │                   #   section nodes over pkg/kit/extract; the poppler PDF reader (-tags poppler)
│   │   └── manifest/       # Manifest parser (go.mod, package.json, pyproject.toml, requirements.txt)
│   ├── faces/              # Face detection & recognition (OpenCV DNN, Caffe SSD + ONNX SFace, agglomerative clustering, KNN classification)
│   ├── relations/          # Discovered document <-> meeting and document <-> document relations:
│   │                       #   proposal signals, Jev judging, per-type cited briefs, decision ledger,
│   │                       #   freshness, and the library find/brief/show read
│   ├── search/             # pkg/kit/search with CodeEagle's ranking (embeddable policy, code-type boost)
│   ├── queue/              # Async job queue with worker pool (face detection, clustering, document enrichment)
│   ├── vectorstore/        # pkg/kit/vectorstore with CodeEagle's embed policy and its Badger persistence (vec.db, vec.idx)
│   ├── embedding/          # Registers the kit's embedding providers; detects which one a project uses
│   ├── transcript/         # Meeting transcripts: loading, speaker identification, enrichment, graph projection
│   ├── watcher/            # Filesystem watcher (fsnotify + gitignore)
│   ├── service/            # Installs the worker at login (systemd user unit, launchd LaunchAgent)
│   └── worker/             # Cross-project supervisor: discovers registered projects, attributes a
│                           #   change to the most specific one, and runs its sync in the right place
├── pkg/jev/                # TypeSafe Jev client (decision model: noul/choice/score); its own module
├── pkg/llm/                # Public LLM client interface + provider registry; its own module
├── pkg/kit/                # The reusable core, its own module (CGO_ENABLED=0, requires no application code;
│   │                       #   see pkg/kit/RELEASING.md for how the application pins it without tags)
│   ├── graph/              # Node, Edge, Store, schema, Matches; graphtest (conformance suite); memstore
│   ├── decide/             # Bounded judgments: choice and yes/no questions; JevJudge (calibrated), LLMJudge (stated)
│   ├── embedding/          # Provider interface and registry; WithInstructions; ollama/, vertex/ providers
│   ├── markdown/           # Markdown into section nodes (and, optionally, list-item nodes)
│   ├── vectorstore/        # HNSW and exact vector search over a Persistence seam
│   ├── search/             # Hybrid ranking (vectors, keywords, centrality) with ranking options
│   ├── topics/             # Topic extraction plug-in, registry, relating through a judge, search breadth; baseten/
│   ├── relate/             # Document <-> document judging, direction rules, gates, hash-keyed ledger
│   └── extract/            # Text and sections from office/ODF/PDF/text files; chatlog/ formats
├── testdata/               # Test fixtures
├── go.mod
├── go.sum
├── Makefile
└── CLAUDE.md               # This file
```

## Reference documents

- `docs/installation.md` — step-by-step setup, including keyring and Google ADC
- `docs/models.md` — every model used, its default, the file it lives in, and
  what to check when changing a version
- `docs/jev.md` — what the decision model is for, where it helps, where it does
  not, and how to use the Go client

## Tech Stack

- **Language:** Go 1.27+
- **CLI Framework:** cobra
- **File Watching:** fsnotify
- **Go AST Parsing:** stdlib `go/ast`, `go/parser`, `go/types`
- **Tree-sitter:** for Python, TypeScript, JavaScript, Java, Rust, C#, Ruby, Shell, Terraform parsing (via `github.com/smacker/go-tree-sitter` bindings)
- **Document Extraction:** OOXML/ODF via stdlib `archive/zip` + `encoding/xml`; PDF via `github.com/dslipak/pdf` (pure Go) by default, or poppler-glib via `github.com/wassup05/poppler-go` under `-tags poppler`. The pure Go path is the default so the project builds and cross-compiles without a system library; `make build` adds the tag when pkg-config finds poppler-glib, and releases carry it on the targets built natively (linux-amd64, darwin-arm64). The cross-compiled ones (linux-arm64, and darwin-amd64, since macOS runners are arm64) take the pure Go path, because a cross-compile cannot link against the runner's copy of a system library
- **Image Processing:** Downscaling (aspect-ratio preserving, max 1024px), LLM-based image description (Ollama/Vertex AI)
- **Face Detection:** OpenCV DNN (Caffe SSD detector + ONNX SFace recognizer) via `gocv.io/x/gocv`; 128-dim L2-normalized embeddings; requires `-tags faces` build and `libopencv-dev`
- **Face Classification:** KNN-based with temporal decay, agglomerative hierarchical clustering, majority voting, auto-assignment at high confidence
- **Graph Storage:** Embedded (BadgerDB with secondary indexes), branch-aware with fallback reads; separate face.db for face embeddings/clusters
- **LLM Integration:** Anthropic API (direct), Vertex AI (Gemini on GCP — Claude is published there but this client speaks only Gemini's API), Baseten (OpenAI-compatible: GLM, DeepSeek, Kimi), Ollama, Claude CLI — extensible via a provider registry
- **Structured output:** Providers that can enforce a JSON Schema do so (`llm.StructuredClient`); those that cannot are asked for JSON and their reply is salvaged
- **Meeting transcripts:** Diarized JSON, content-sniffed; deterministic name-hint extraction with Jaro-Winkler variant matching, LLM adjudication, cross-recording identity resolution
- **Config:** viper (YAML config loading)
- **Testing:** stdlib `testing` + testify

## Development Guidelines

### Generative enrichment and the code path

Sync and watch never construct an agents LLM client or call generative models
for service summaries, LLM linking, topics, or image descriptions. Generic
parsing publishes raw text/sections and image metadata immediately, replaying
completed enrichment from the content-hash cache when available. On the default
branch, package cards and freshness decisions publish without a model, and
`auto_summarize` queues package refresh intent. `auto_link` persists LLM-link jobs.
The daemon executes model work in its background lane; feature branches and
detached checkouts never generate their own summaries. Non-git projects use
their `default` scope.

Without a daemon, run `summarize [--package P] [--force]`, `link --llm`, and
`queue run` explicitly on the default branch. Plain `link` is deterministic.
Package summaries use public-surface freshness decisions, a five-second settle
delay, thirty-minute debounce, persisted hourly caps and daily reservations;
body-only edits stay fresh. `--force` bypasses freshness/debounce but retains
spend limits. Current cards and stale/approximate summary flags are properties
on package nodes; cards do not change embedding text. See docs/worker.md for
configuration and accounting. Pattern/architecture summaries are not automatic.

### Build & Test
```bash
make build          # Build the CLI binary
make test           # Run all tests
make test-fast      # Run tests without race detector
make lint           # Run golangci-lint
make fmt            # Format code
```

### Test Ground
Use `/home/imyousuf/projects/opal-app` as the primary test codebase for integration testing and validating the knowledge graph. This is a large multi-language monorepo (Go, Python, TypeScript) with 45+ services, extensive docs, and complex inter-service dependencies — representative of real-world usage.

### Reference Project

Use [agentic-test-runner](https://github.com/imyousuf/agentic-test-runner) (`/home/imyousuf/projects/gopath/src/github.com/imyousuf/agentic-test-runner`) as architectural inspiration. It demonstrates the Go patterns to follow in this project:

- **Project layout:** `cmd/` entry point, `internal/` for implementation, `pkg/` for public interfaces
- **CLI framework:** cobra with persistent flags, subcommand registration, viper flag binding
- **Config management:** viper with defaults -> config file -> env vars -> CLI flags hierarchy, struct-based config with `Unmarshal`
- **LLM integration:** provider-agnostic `pkg/llm.Client` interface with a provider registry pattern (`RegisterProvider` + factory functions), support for multiple backends (API and CLI)
- **Agent loop:** conversation history management, tool execution with results fed back, iteration limits, timeout via context, metrics tracking (tokens, tool calls, duration)
- **Tool registry:** interface-driven tool system (`Name()`, `Description()`, `Parameters()`, `Execute()`) with a central registry
- **Error handling:** wrapped errors with `fmt.Errorf("context: %w", err)`, early returns, no panic
- **Testing:** stdlib `testing` (no testify), table-driven tests
- **Makefile:** `build`, `test`, `lint`, `fmt`, `tidy` targets with `LDFLAGS="-s -w"`

### Principles
- Incremental graph updates over full rebuilds
- Parsers are pluggable — adding a new language should only require implementing the parser interface
- Agents are read-only — they query the graph and advise, never modify code
- Embedded storage by default — no external DB dependency for basic usage
- CLI-first — no web UI (keep it terminal-native)
- Never assert an identity the evidence does not support — an unidentified
  speaker is a correct outcome, a misattributed one corrupts the graph silently
- Ground extracted claims in verbatim quotes, and record whether the quote
  checks out rather than assuming it does
