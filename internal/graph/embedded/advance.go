package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"sort"
	"strings"
)

type FileReplacement struct {
	Path       string
	Nodes      []*graph.Node
	Edges      []*graph.Edge
	References []FileIndexEntry // parser evidence, never graph node properties
}
type MainBatch struct {
	Files     []FileReplacement
	Linked    map[string][]*graph.Edge
	Inventory []layers.Mutation
	// Shared contains structural contributions for each replaced source path.
	// Empty slices remove that path's old contributions.
	Shared      map[string][]*graph.Node
	SharedEdges map[string][]*graph.Edge
	// ChunkOperations is a test/operational cap; zero uses Badger's size limit.
	ChunkOperations int
}
type Publication struct {
	Preparing   bool
	Next, Total int
}
type journalMutation struct {
	Key, Value []byte
	Remove     bool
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

// PublishMain plans against a single base transaction. Ordinary advances publish
// all files, linked edges and inventory in one commit. Oversized batches first
// persist the complete intent, then publish resumable atomic chunks while the
// view has a durable publishing marker. No chunk can outrun its journal cursor.
func (s *BranchStore) PublishMain(ctx context.Context, b MainBatch) error {
	unlock := s.lockNotifications()
	defer unlock()
	if err := s.resumeMain(ctx, 0); err != nil {
		return err
	}
	txn := s.db.NewTransaction(true)
	defer txn.Discard()
	var deletes, sets []fileMutation
	for _, f := range b.Files {
		ms, err := s.fileMutations(ctx, txn, f.Path, f.Nodes, f.Edges, f.References...)
		if err != nil {
			return err
		}
		for _, m := range ms {
			if m.remove {
				deletes = append(deletes, m)
			} else {
				sets = append(sets, m)
			}
		}
	}
	shared, err := s.sharedMutations(ctx, txn, b.Shared)
	if err != nil {
		return err
	}
	ms := append(deletes, sets...)
	ms = append(ms, shared...)
	sharedEdges, err := s.sharedEdgeMutations(ctx, txn, b.SharedEdges)
	if err != nil {
		return err
	}
	ms = append(ms, sharedEdges...)
	linked, err := s.linkMutations(ctx, txn, b.Linked)
	if err != nil {
		return err
	}
	ms = append(ms, linked...)
	for _, m := range b.Inventory {
		if !strings.HasPrefix(string(m.Key), "mi\x00") && !strings.HasPrefix(string(m.Key), "mf\x00") {
			return errors.New("invalid main inventory mutation")
		}
		ms = append(ms, fileMutation{key: m.Key, value: m.Value, remove: m.Remove})
	}
	if err := s.bumpGeneration(txn); err != nil {
		return err
	}
	for _, m := range ms {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = m.apply(txn); err != nil {
			break
		}
	}
	if err == nil && (b.ChunkOperations <= 0 || len(ms) <= b.ChunkOperations) {
		return s.commitNotified(txn, ms)
	}
	if err != nil && !errors.Is(err, badger.ErrTxnTooBig) {
		return err
	}
	txn.Discard()
	p := Publication{Preparing: true, Total: len(ms)}
	if err := s.savePublication(p); err != nil {
		return err
	}
	// Intent records are immutable. An interrupted preparation has not changed
	// main and is discarded on resume; only a complete ready journal is applied.
	for i, m := range ms {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := json.Marshal(journalMutation{Key: m.key, Value: m.value, Remove: m.remove})
		if err != nil {
			return err
		}
		if err := s.db.Update(func(txn *badger.Txn) error { return txn.Set(journalKey(s.writeBranch, i), data) }); err != nil {
			return err
		}
	}
	p.Preparing = false
	if err := s.savePublication(p); err != nil {
		return err
	}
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
	unlock := s.lockNotifications()
	defer unlock()
	return s.resumeMain(ctx, 0)
}
func (s *BranchStore) resumeMain(ctx context.Context, cap int) error {
	p, err := s.Publishing(ctx)
	if err != nil || p == nil {
		return err
	}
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
		if err := s.bumpGeneration(txn); err != nil {
			txn.Discard()
			return err
		}
		start := p.Next
		var chunk []fileMutation
		for p.Next < p.Total && (cap <= 0 || len(chunk) < cap) {
			item, err := txn.Get(journalKey(s.writeBranch, p.Next))
			if err != nil {
				txn.Discard()
				return err
			}
			var j journalMutation
			if err := item.Value(func(b []byte) error { return json.Unmarshal(b, &j) }); err != nil {
				txn.Discard()
				return err
			}
			m := fileMutation{key: j.Key, value: j.Value, remove: j.Remove}
			if err := m.apply(txn); errors.Is(err, badger.ErrTxnTooBig) && len(chunk) > 0 {
				break
			} else if err != nil {
				txn.Discard()
				return err
			}
			chunk = append(chunk, m)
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
		err := s.commitNotified(txn, chunk)
		txn.Discard()
		if err != nil {
			return err
		}
	}
	for i := 0; i < p.Total; i++ {
		if err := s.db.Update(func(txn *badger.Txn) error { return txn.Delete(journalKey(s.writeBranch, i)) }); err != nil {
			return err
		}
	}
	return s.db.Update(func(txn *badger.Txn) error { return txn.Delete(publicationKey(s.writeBranch)) })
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
