package embedded

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"os"
	"sort"
	"strings"
	"time"
)

type FileReplacement struct {
	Path       string
	Nodes      []*graph.Node
	Edges      []*graph.Edge
	References []FileIndexEntry // parser evidence, never graph node properties
}
type MainBatch struct {
	// CaptureFile observes each replacement before graph writes begin. It must
	// not retain parser data or modify the graph.
	CaptureFile func(context.Context, FileReplacement) error
	loadFile    func(context.Context, string) (FileReplacement, error)
	Files       []FileReplacement
	Linked      map[string][]*graph.Edge
	Inventory   []layers.Mutation
	// Shared contains structural contributions for each replaced source path.
	// Empty slices remove that path's old contributions.
	Shared      map[string][]*graph.Node
	SharedEdges map[string][]*graph.Edge
	// ChunkOperations is a test/operational cap; zero uses 4096 operations,
	// additionally bounded by Badger's transaction size limit.
	ChunkOperations int
}
type Publication struct {
	Ordered     bool // negative journal indices hold sets and subsequent phases
	Deletes     int
	Preparing   bool
	Next, Total int
}
type journalMutation struct {
	Key, Value []byte
	Remove     bool
}

// Binary journal values avoid JSON's base64 expansion of keys and values.
// Legacy JSON records remain readable after an interrupted older publication.
func encodeJournal(m fileMutation) []byte {
	data := make([]byte, 6+len(m.key)+len(m.value))
	data[0] = 1
	if m.remove {
		data[1] = 1
	}
	binary.BigEndian.PutUint32(data[2:6], uint32(len(m.key)))
	copy(data[6:], m.key)
	copy(data[6+len(m.key):], m.value)
	return data
}

// data must be owned by the caller for the lifetime of the returned mutation.
func decodeJournal(data []byte) (fileMutation, error) {
	if len(data) > 0 && data[0] == 1 {
		if len(data) < 6 || data[1] > 1 {
			return fileMutation{}, errors.New("invalid publication journal")
		}
		keyLen := binary.BigEndian.Uint32(data[2:6])
		if uint64(keyLen) > uint64(len(data)-6) {
			return fileMutation{}, errors.New("invalid publication journal key length")
		}
		n := int(keyLen)
		return fileMutation{key: data[6 : 6+n], value: data[6+n:], remove: data[1] == 1}, nil
	}
	var j journalMutation
	if err := json.Unmarshal(data, &j); err != nil {
		return fileMutation{}, err
	}
	return fileMutation{key: j.Key, value: j.Value, remove: j.Remove}, nil
}

func publicationKey(scope string) []byte { return []byte("publication\x00" + scope + "\x00") }
func journalKey(scope string, i int) []byte {
	return []byte(fmt.Sprintf("publication-op\x00%s\x00%012d", scope, i))
}
func (s *BranchStore) Publishing(ctx context.Context) (*Publication, error) {
	var p *Publication
	err := s.read(ctx, func(txn *badger.Txn) error {
		item, err := txn.Get(publicationKey(s.writeBranch))
		if errors.Is(err, badger.ErrKeyNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return item.Value(func(b []byte) error { p = &Publication{}; return json.Unmarshal(b, p) })
	})
	return p, err
}

// PublishMain journals one file at a time against a pinned base. Separate
// journal lanes preserve global file deletes-before-sets without retaining the
// whole mutation plan. Main stays marked publishing until the final generation.
func (s *BranchStore) PublishMain(ctx context.Context, b MainBatch) error {
	if err := s.waitSearchWrites(ctx); err != nil {
		return err
	}
	unlock := s.lockNotifications()
	defer unlock()
	if err := s.resumeMain(ctx, 0); err != nil {
		return err
	}
	finishJournal := mainPhase("journal", "")
	defer finishJournal()
	base := s.db.NewTransaction(false)
	defer base.Discard()
	p := Publication{Preparing: true, Ordered: true}
	if err := s.savePublication(p); err != nil {
		return err
	}
	txn := s.db.NewTransaction(true)
	defer func() { txn.Discard() }()
	pending, size := 0, 0
	// Leave ample room for the durable cursor, including on the deliberately
	// tiny stores used by conformance tests.
	maxPending := int(min(1024, max(1, s.db.MaxBatchCount()/4)))
	maxBytes := int(min(1<<20, max(1, s.db.MaxBatchSize()/4)))
	flush := func() error {
		data, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if err := txn.Set(publicationKey(s.writeBranch), data); err != nil {
			return err
		}
		if err := txn.Commit(); err != nil {
			return err
		}
		txn = s.db.NewTransaction(true)
		pending, size = 0, 0
		return nil
	}
	appendMutation := func(m fileMutation, deletion bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		data := encodeJournal(m)
		i := -(p.Total - p.Deletes) - 1
		if deletion {
			i = p.Deletes
		}
		err := txn.Set(journalKey(s.writeBranch, i), data)
		if errors.Is(err, badger.ErrTxnTooBig) && pending > 0 {
			if err := flush(); err != nil {
				return err
			}
			err = txn.Set(journalKey(s.writeBranch, i), data)
		}
		if err != nil {
			return err
		}
		p.Total++
		if deletion {
			p.Deletes++
		}
		pending++
		size += len(data) + len(journalKey(s.writeBranch, i)) + 64
		if pending >= maxPending || size >= maxBytes {
			return flush()
		}
		return nil
	}
	for _, f := range b.Files {
		if b.loadFile != nil {
			var err error
			f, err = b.loadFile(ctx, f.Path)
			if err != nil {
				return err
			}
		}
		if b.CaptureFile != nil {
			if err := b.CaptureFile(ctx, f); err != nil {
				return err
			}
		}
		ms, err := s.fileMutations(ctx, base, f.Path, f.Nodes, f.Edges, f.References...)
		if err != nil {
			return err
		}
		for _, m := range ms {
			if err := appendMutation(m, m.remove); err != nil {
				return err
			}
		}
	}
	// Structural contributions must be reconciled together: several files can
	// contribute to the same canonical node/edge.
	shared, err := s.sharedMutations(ctx, base, b.Shared)
	if err != nil {
		return err
	}
	for _, m := range shared {
		if err := appendMutation(m, false); err != nil {
			return err
		}
	}
	sharedEdges, err := s.sharedEdgeMutations(ctx, base, b.SharedEdges)
	if err != nil {
		return err
	}
	for _, m := range sharedEdges {
		if err := appendMutation(m, false); err != nil {
			return err
		}
	}
	paths := make([]string, 0, len(b.Linked))
	for path := range b.Linked {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		ms, err := s.linkMutations(ctx, base, map[string][]*graph.Edge{path: b.Linked[path]})
		if err != nil {
			return err
		}
		for _, m := range ms {
			if err := appendMutation(m, false); err != nil {
				return err
			}
		}
	}
	for _, m := range b.Inventory {
		if !strings.HasPrefix(string(m.Key), "mi\x00") && !strings.HasPrefix(string(m.Key), "mf\x00") {
			return errors.New("invalid main inventory mutation")
		}
		if err := appendMutation(fileMutation{key: m.Key, value: m.Value, remove: m.Remove}, false); err != nil {
			return err
		}
	}
	p.Preparing = false
	if err := flush(); err != nil {
		return err
	}
	base.Discard()
	finishJournal()
	return s.resumeMain(ctx, b.ChunkOperations)
}
func (s *BranchStore) savePublication(p Publication) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.db.Update(func(txn *badger.Txn) error { return txn.Set(publicationKey(s.writeBranch), data) })
}
func (s *BranchStore) ResumeMain(ctx context.Context) error {
	if err := s.waitSearchWrites(ctx); err != nil {
		return err
	}
	unlock := s.lockNotifications()
	defer unlock()
	return s.resumeMain(ctx, 0)
}
func (s *BranchStore) resumeMain(ctx context.Context, cap int) error {
	return s.resumeMainWithByteLimit(ctx, cap, 1<<20)
}

func (s *BranchStore) resumeMainWithByteLimit(ctx context.Context, cap, byteLimit int) error {
	if cap <= 0 {
		cap = 4096
	}
	p, err := s.Publishing(ctx)
	if err != nil || p == nil {
		return err
	}
	finishReplay := mainPhase("replay", "")
	defer finishReplay()
	if p.Preparing {
		// No graph mutation was published. Leave orphan journal rows to the same
		// cleanup below; the caller prepares a fresh batch from the committed base.
		p.Next = p.Total
	}
	for p.Next < p.Total {
		if err := ctx.Err(); err != nil {
			return err
		}
		txn := s.db.NewTransaction(true)
		start := p.Next
		var chunk []fileMutation
		chunkBytes := 0
		for p.Next < p.Total && (cap <= 0 || len(chunk) < cap) {
			item, err := txn.Get(journalKey(s.writeBranch, p.journalIndex(p.Next)))
			if err != nil {
				txn.Discard()
				return err
			}
			data, err := item.ValueCopy(nil)
			if err != nil {
				txn.Discard()
				return err
			}
			m, err := decodeJournal(data)
			if err != nil {
				txn.Discard()
				return err
			}
			// Badger can treat large values as tiny value-log pointers for its
			// transaction limit; still bound the actual retained key/value heap.
			size := len(m.key) + len(m.value) + 64
			if len(chunk) > 0 && chunkBytes+size > byteLimit {
				break
			}
			if err := m.apply(txn); errors.Is(err, badger.ErrTxnTooBig) && len(chunk) > 0 {
				txn.Discard()
				txn = s.db.NewTransaction(true)
				for _, done := range chunk {
					if err := done.apply(txn); err != nil {
						txn.Discard()
						return err
					}
				}
				break
			} else if err != nil {
				txn.Discard()
				return err
			}
			chunk = append(chunk, m)
			chunkBytes += size
			p.Next++
		}
		if p.Next == start {
			txn.Discard()
			return badger.ErrTxnTooBig
		}
		data, _ := json.Marshal(p)
		// Reserve cursor space by keeping chunks below the actual Badger limit.
		if err := txn.Set(publicationKey(s.writeBranch), data); err != nil {
			txn.Discard()
			p.Next = start
			if errors.Is(err, badger.ErrTxnTooBig) && len(chunk) > 1 {
				cap = max(1, len(chunk)/2)
				continue
			}
			return err
		}
		// A chunk can end between a structural node's index placeholder and
		// its final value. Do not decode/clone partial nodes for listeners.
		// Invalidate while publishing; completion emits the new generation.
		err := s.commitNotified(txn, nil)
		txn.Discard()
		if err != nil {
			return err
		}
	}
	finishReplay()
	finishCleanup := mainPhase("cleanup", "")
	defer finishCleanup()
	cleanupCap := 1024
	for i := 0; i < p.Total; {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.db.Update(func(txn *badger.Txn) error {
			for j := i; j < min(i+cleanupCap, p.Total); j++ {
				if err := txn.Delete(journalKey(s.writeBranch, p.journalIndex(j))); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			if errors.Is(err, badger.ErrTxnTooBig) && cleanupCap > 1 {
				cleanupCap /= 2
				continue
			}
			return err
		}
		i += cleanupCap
	}
	txn := s.db.NewTransaction(true)
	defer txn.Discard()
	if !p.Preparing {
		if err := s.bumpGeneration(txn); err != nil {
			return err
		}
	}
	if err := txn.Delete(publicationKey(s.writeBranch)); err != nil {
		return err
	}
	return s.commitNotified(txn, nil)
}

// Phase lines deliberately avoid filenames, repository data, and graph values.
// The returned closure is idempotent so failures also report elapsed time.
func mainPhase(phase, detail string) func() {
	if os.Getenv("CODEEAGLE_TIMINGS") != "1" {
		return func() {}
	}
	start := time.Now()
	done := false
	return func() {
		if !done {
			done = true
			fmt.Fprintf(os.Stderr, "main %s %s elapsed_ms=%d\n", phase, detail, time.Since(start).Milliseconds())
		}
	}
}
func (s *BranchStore) linkMutations(ctx context.Context, txn *badger.Txn, linked map[string][]*graph.Edge) ([]fileMutation, error) {
	var out []fileMutation
	var paths []string
	for p := range linked {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, path := range paths {
		ids, err := ownedEdgeIDs(txn, s.writeBranch, path)
		if err != nil {
			return nil, err
		}
		remove := func(e *graph.Edge) {
			for _, k := range [][]byte{edgeKey(s.writeBranch, e.ID), indexEdgeKey(s.writeBranch, e.SourceID, e.Type, e.ID), indexReverseEdgeKey(s.writeBranch, e.TargetID, e.Type, e.ID), fileIndexKey(prefixOwner, s.writeBranch, e.Properties[PropOwnerPath], e.ID)} {
				out = append(out, fileMutation{key: k, remove: true})
			}
		}
		for _, id := range ids {
			e, err := getEdgeInTxn(txn, s.writeBranch, id)
			if errors.Is(err, badger.ErrKeyNotFound) {
				// An owner row left by older code; its edge is already gone.
				out = append(out, fileMutation{key: fileIndexKey(prefixOwner, s.writeBranch, path, id), remove: true})
				continue
			}
			if err != nil {
				return nil, err
			}
			if e.Properties["linker_lane"] != "" {
				remove(e)
			}
		}
		for _, e := range linked[path] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if e == nil || e.Properties["linker_lane"] == "" {
				return nil, errors.New("linked edge missing provenance")
			}
			if old, err := getEdgeInTxn(txn, s.writeBranch, e.ID); err == nil {
				remove(old)
			}
			copy := edgeWithOwner(e, path)
			data, err := json.Marshal(copy)
			if err != nil {
				return nil, err
			}
			out = append(out, []fileMutation{{key: edgeKey(s.writeBranch, copy.ID), value: data}, {key: indexEdgeKey(s.writeBranch, copy.SourceID, copy.Type, copy.ID)}, {key: indexReverseEdgeKey(s.writeBranch, copy.TargetID, copy.Type, copy.ID)}, {key: fileIndexKey(prefixOwner, s.writeBranch, path, copy.ID)}}...)
		}
	}
	return out, nil
}

func (p Publication) journalIndex(i int) int {
	if p.Ordered && i >= p.Deletes {
		return -(i - p.Deletes) - 1
	}
	return i
}
