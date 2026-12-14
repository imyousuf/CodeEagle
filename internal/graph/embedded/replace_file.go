package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// fileMutation is one already-validated key change. Keeping the plan lets us
// retry an oversized transaction without re-reading a partially deleted file.
type fileMutation struct {
	key, value []byte
	remove     bool
}

func (m fileMutation) apply(txn *badger.Txn) error {
	if err := indexDegreeMutation(txn, m.key, m.value, m.remove); err != nil {
		return err
	}
	if err := indexSharedMutation(txn, m.key, m.value, m.remove); err != nil {
		return err
	}
	if err := indexNodeMutation(txn, m.key, m.value, m.remove); err != nil {
		return err
	}
	if m.remove {
		return txn.Delete(m.key)
	}
	return txn.Set(m.key, m.value)
}

// ReplaceFile replaces the write scope's file nodes, indexes and connected
// edges. Like DeleteByFile, it removes incoming as well as outgoing edges.
// Ordinary files publish atomically in one transaction. Oversized files publish
// several atomic chunks, each with its own generation; fresh/wait acknowledge
// only a successful whole code job, never a partial chunk. Only ErrTxnTooBig
// triggers ordered chunk commits; oversized files can be partially visible
// (or partially written on error), and their callers must serialize writes
// and retry the whole file on failure. No fallback scope is modified.
func (s *BranchStore) ReplaceFile(ctx context.Context, path string, nodes []*graph.Node, edges []*graph.Edge) error {
	return s.ReplaceFileWithReferences(ctx, path, nodes, edges, nil)
}

// ReplaceFileWithReferences atomically replaces graph data and parser evidence
// using the same generations, notification and oversized-file policy as ReplaceFile.
func (s *BranchStore) ReplaceFileWithReferences(ctx context.Context, path string, nodes []*graph.Node, edges []*graph.Edge, references []FileIndexEntry) error {
	if err := s.waitSearchWrites(ctx); err != nil {
		return err
	}
	for {
		err := s.replaceFileOnce(ctx, path, nodes, edges, references...)
		if !errors.Is(err, badger.ErrConflict) {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

func (s *BranchStore) replaceFileOnce(ctx context.Context, path string, nodes []*graph.Node, edges []*graph.Edge, references ...FileIndexEntry) error {
	unlock := s.lockNotifications()
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	txn := s.db.NewTransaction(true)
	if err := s.bumpGeneration(txn); err != nil {
		txn.Discard()
		return err
	}
	mutations, err := s.fileMutations(ctx, txn, path, nodes, edges, references...)
	if err != nil {
		txn.Discard()
		return err
	}
	if mutations == nil {
		mutations = []fileMutation{}
	}
	for _, m := range mutations {
		if err = ctx.Err(); err != nil {
			break
		}
		if err = m.apply(txn); err != nil {
			break
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = s.commitNotified(txn, mutations)
	}
	txn.Discard()
	if !errors.Is(err, badger.ErrTxnTooBig) {
		return err
	}
	return s.commitFileChunks(ctx, mutations)
}

func (s *BranchStore) commitFileChunks(ctx context.Context, mutations []fileMutation) error {
	txn := s.db.NewTransaction(true)
	defer func() { txn.Discard() }()
	if err := s.bumpGeneration(txn); err != nil {
		return err
	}
	pending := 0
	var committed []fileMutation
	for _, m := range mutations {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := m.apply(txn)
		if errors.Is(err, badger.ErrTxnTooBig) && pending > 0 {
			// A node also updates derived indexes/counters. Discard any
			// partial auxiliary writes from the mutation that did not fit.
			txn.Discard()
			txn = s.db.NewTransaction(true)
			if err := s.bumpGeneration(txn); err != nil {
				return err
			}
			for _, done := range committed {
				if err := done.apply(txn); err != nil {
					return err
				}
			}
			if err := s.commitNotified(txn, committed); err != nil {
				return fmt.Errorf("commit file chunk: %w", err)
			}
			txn = s.db.NewTransaction(true)
			if err := s.bumpGeneration(txn); err != nil {
				return err
			}
			pending = 0
			committed = nil
			err = m.apply(txn)
		}
		if err != nil {
			return fmt.Errorf("write file chunk: %w", err)
		}
		pending++
		committed = append(committed, m)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.commitNotified(txn, committed)
}

func (s *BranchStore) fileMutations(ctx context.Context, txn *badger.Txn, path string, nodes []*graph.Node, edges []*graph.Edge, references ...FileIndexEntry) ([]fileMutation, error) {
	b := s.writeBranch
	if err := validateIndexComponents(b, path); err != nil {
		return nil, err
	}
	var out []fileMutation
	deleted := make(map[string]bool)
	del := func(key []byte) {
		if !deleted[string(key)] {
			deleted[string(key)] = true
			out = append(out, fileMutation{key: key, remove: true})
		}
	}
	set := func(key, value []byte) { out = append(out, fileMutation{key: key, value: value}) }
	nodeIndexes := func(n *graph.Node, visit func([]byte)) {
		visit(indexTypeKey(b, n.Type, n.ID))
		if n.FilePath != "" {
			visit(indexFileKey(b, n.FilePath, n.ID))
		}
		if n.Package != "" {
			visit(indexPkgKey(b, n.Package, n.ID))
		}
		if role := nodeArchRole(n); role != "" {
			visit(indexRoleKey(b, role, n.ID))
		}
	}
	edgeIndexes := func(e *graph.Edge, visit func([]byte)) {
		visit(indexEdgeKey(b, e.SourceID, e.Type, e.ID))
		visit(indexReverseEdgeKey(b, e.TargetID, e.Type, e.ID))
		if owner := e.Properties[PropOwnerPath]; owner != "" {
			visit(fileIndexKey(prefixOwner, b, owner, e.ID))
		}
	}
	// edgeIDs maps each edge to the index rows that led to it. An index
	// written by older code can hold a row whose edge is gone; that row is
	// deleted rather than failing the publication.
	edgeIDs := make(map[string][][]byte)
	if err := removeFileEntries(txn, b, path, "", del); err != nil {
		return nil, err
	}
	owned, err := ownedEdgeIDs(txn, b, path)
	if err != nil {
		return nil, err
	}
	for _, id := range owned {
		edgeIDs[id] = append(edgeIDs[id], fileIndexKey(prefixOwner, b, path, id))
	}
	ids, err := scanIndexPrefix(txn, []byte(fmt.Sprintf("%s%s:%s:", prefixIdxFile, b, path)))
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := getNodeInTxn(txn, b, id)
		if err != nil {
			return nil, err
		}
		if n.FilePath != path {
			continue
		}
		nodeIndexes(n, del)
		del(nodeKey(b, id))
		for _, prefix := range []string{prefixIdxEdge, prefixIdxReverseEdge} {
			for _, row := range scanIndexRows(txn, []byte(fmt.Sprintf("%s%s:%s:", prefix, b, id))) {
				edgeIDs[row.id] = append(edgeIDs[row.id], row.key)
			}
		}
	}
	for id, rows := range edgeIDs {
		e, err := getEdgeInTxn(txn, b, id)
		if errors.Is(err, badger.ErrKeyNotFound) {
			for _, k := range rows {
				del(k)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		edgeIndexes(e, del)
		del(edgeKey(b, id))
	}
	// Parsers may also emit shared package nodes. Overwriting one must clean
	// its old indexes without deleting edges owned by other files.
	for _, n := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if n == nil {
			return nil, fmt.Errorf("replace file %s: nil node", path)
		}
		data, err := json.Marshal(n)
		if err != nil {
			return nil, fmt.Errorf("marshal node %s: %w", n.ID, err)
		}
		// File-owned nodes were decoded and all their indexes removed above.
		// Only shared nodes need another lookup and per-node index cleanup.
		if !deleted[string(nodeKey(b, n.ID))] {
			old, err := getNodeInTxn(txn, b, n.ID)
			if err == nil {
				nodeIndexes(old, del)
				if err := removeFileEntries(txn, b, old.FilePath, old.ID, del); err != nil {
					return nil, err
				}
			} else if !errors.Is(err, badger.ErrKeyNotFound) {
				return nil, err
			}
		}
		// Deletions must precede additions even if duplicate IDs occur in parse
		// output; consolidate them below before applying the plan.
		set(nodeKey(b, n.ID), data)
		nodeIndexes(n, func(k []byte) { set(k, nil) })
		if err := putNodeEntries(b, n, set); err != nil {
			return nil, err
		}
	}
	for _, ref := range references {
		if ref.FilePath != path || ref.Name == "" || ref.NodeID == "" {
			return nil, fmt.Errorf("reference does not belong to file %s: %+v", path, ref)
		}
		if (ref.Kind == "call" || ref.Kind == "reference") && (ref.Line < 1 || ref.Col < 1) {
			return nil, fmt.Errorf("invalid site position for %s", ref.Name)
		}
	}
	if err := putFileEntries(prefixRef, b, references, set); err != nil {
		return nil, err
	}
	for _, e := range edges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e == nil {
			return nil, fmt.Errorf("replace file %s: nil edge", path)
		}
		e = edgeWithOwner(e, path)
		if err := validateIndexComponents(e.ID, e.Properties[PropOwnerPath]); err != nil {
			return nil, err
		}
		data, err := json.Marshal(e)
		if err != nil {
			return nil, fmt.Errorf("marshal edge %s: %w", e.ID, err)
		}
		if _, seen := edgeIDs[e.ID]; !seen {
			old, err := getEdgeInTxn(txn, b, e.ID)
			if err == nil {
				edgeIndexes(old, del)
			} else if !errors.Is(err, badger.ErrKeyNotFound) {
				return nil, err
			}
		}
		set(edgeKey(b, e.ID), data)
		edgeIndexes(e, func(k []byte) { set(k, nil) })
	}
	// Stable partition: all stale indexes are removed before new indexes are
	// installed, including indexes shared by old and replacement records.
	ordered := make([]fileMutation, 0, len(out))
	for _, m := range out {
		if m.remove {
			ordered = append(ordered, m)
		}
	}
	for _, m := range out {
		if !m.remove {
			ordered = append(ordered, m)
		}
	}
	return ordered, nil
}
