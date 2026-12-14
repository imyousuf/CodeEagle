package embedded

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/badgerutil"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Key prefixes for the BadgerDB key scheme.
const (
	prefixNode           = "n:"
	prefixEdge           = "e:"
	prefixIdxType        = "idx:type:"
	prefixIdxFile        = "idx:file:"
	prefixIdxPkg         = "idx:pkg:"
	prefixIdxEdge        = "idx:edge:"
	prefixIdxReverseEdge = "idx:redge:"
	prefixIdxRole        = "idx:role:"
)

// BranchStore implements graph.Store using BadgerDB with branch-aware key prefixes.
// All keys are prefixed with the branch name, enabling N-branch support in a single DB.
type BranchStore struct {
	db           *badger.DB
	notify       *notifications
	layerRuntime *layerRuntime
	physical     bool // explicit administrative view; never used by user reads
	writeBranch  string
	readBranches []string // ordered by priority; first branch wins for duplicate IDs
	// path is where this database lives, so an operation taking another
	// database as an argument can tell whether it is the same one.
	path string
	// borrowed marks a view over another store's handle, which that store
	// owns and closes.
	borrowed      bool
	closeOnce     sync.Once
	closeErr      error
	afterClose    func() error
	searchUpgrade *searchUpgradeState
}

// View returns a store over the same database with its own write scope and
// read path. It shares this store's handle, because Badger allows one writer
// per directory and a second store cannot be opened in the same process. The
// view's Close does nothing; closing the original closes both.
func (s *BranchStore) View(write string, reads []string) *BranchStore {
	return &BranchStore{
		db:            s.db,
		notify:        s.notify,
		layerRuntime:  s.layerRuntime,
		physical:      s.physical,
		writeBranch:   write,
		readBranches:  append([]string(nil), reads...),
		path:          s.path,
		borrowed:      true,
		searchUpgrade: s.searchUpgrade,
	}
}

// PhysicalView exposes stored graph rows for administrative inspection, not
// the synthesized view. It is borrowed and does not own the database handle.
// Logically retired rows stay hidden while background cleanup removes them.
func (s *BranchStore) PhysicalView(write string, reads []string) *BranchStore {
	v := s.View(write, reads)
	v.physical = true
	return v
}

// WithReadScopes returns a view that writes where this store does and also
// reads the given scopes, after its own.
func (s *BranchStore) WithReadScopes(extra ...string) *BranchStore {
	return s.View(s.writeBranch, appendScopes(append([]string(nil), s.readBranches...), extra...))
}

// NewBranchStore opens (or creates) a BadgerDB-backed graph store at dbPath with
// the given write branch and read branches (ordered by priority).
// The DB is opened in read-write mode with an exclusive lock.
func NewBranchStore(dbPath, writeBranch string, readBranches []string) (*BranchStore, error) {
	opts := graphWriterOptions(dbPath)
	db, err := badger.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("open badger db: %w", err)
	}
	if err := backfillLookups(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := backfillPackageGroups(db); err != nil {
		db.Close()
		return nil, err
	}
	s := &BranchStore{db: db, notify: newNotifications(), layerRuntime: &layerRuntime{}, writeBranch: writeBranch, readBranches: readBranches, path: dbPath}
	if err := s.startSearchUpgrade(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// NewReadOnlyBranchStore opens a BadgerDB-backed graph store in read-only mode,
// allowing concurrent access from multiple processes. If the WAL has unrecovered
// entries (e.g., after a crash), it briefly opens in write mode to repair, then
// re-opens as read-only.
func NewReadOnlyBranchStore(dbPath, writeBranch string, readBranches []string) (*BranchStore, error) {
	db, err := openBadgerReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	return &BranchStore{db: db, notify: newNotifications(), layerRuntime: &layerRuntime{}, writeBranch: writeBranch, readBranches: readBranches, path: dbPath}, nil
}

// openBadgerReadOnly tries to open BadgerDB in read-only mode. If the WAL needs
// recovery (ErrTruncateNeeded), it briefly opens in read-write mode to flush the
// WAL, closes, and retries read-only.
func openBadgerReadOnly(dbPath string) (*badger.DB, error) {
	opts := badgerutil.TunedOptionsReadOnly(dbPath, badgerutil.DBRolePrimary)

	db, err := badger.Open(opts)
	if err == nil {
		return db, nil
	}

	// If the error isn't about WAL recovery, give up.
	if !strings.Contains(err.Error(), "truncate required") {
		return nil, fmt.Errorf("open badger db (read-only): %w", err)
	}

	// WAL needs recovery — briefly open in write mode to let BadgerDB
	// auto-recover the WAL, then close and retry read-only.
	repairOpts := badgerutil.TunedOptions(dbPath, badgerutil.DBRolePrimary)
	repairDB, repairErr := badger.Open(repairOpts)
	if repairErr != nil {
		return nil, fmt.Errorf("repair badger WAL: %w", repairErr)
	}
	repairDB.Close()

	// Retry read-only.
	db, err = badger.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("open badger db (read-only after repair): %w", err)
	}
	return db, nil
}

// NewStore opens (or creates) a BadgerDB-backed graph store at dbPath.
// Backward-compatible wrapper that uses branch "default" for all operations.
func NewStore(dbPath string) (*BranchStore, error) {
	return NewBranchStore(dbPath, "default", []string{"default"})
}

// WriteBranch returns the branch used for write operations.
func (s *BranchStore) WriteBranch() string { return s.writeBranch }

// ReadBranches returns the ordered list of branches used for read operations.
func (s *BranchStore) ReadBranches() []string { return s.readBranches }

// --- branch-aware key functions ---

// nodeKey returns the primary key for a node in the given branch.
func nodeKey(branch, id string) []byte { return []byte(prefixNode + branch + ":" + id) }

// edgeKey returns the primary key for an edge in the given branch.
func edgeKey(branch, id string) []byte { return []byte(prefixEdge + branch + ":" + id) }

// indexTypeKey returns a secondary index key for node type lookup.
func indexTypeKey(branch string, nodeType graph.NodeType, id string) []byte {
	return []byte(fmt.Sprintf("%s%s:%s:%s", prefixIdxType, branch, nodeType, id))
}

// indexFileKey returns a secondary index key for file path lookup.
func indexFileKey(branch, filePath, id string) []byte {
	return []byte(fmt.Sprintf("%s%s:%s:%s", prefixIdxFile, branch, filePath, id))
}

// indexPkgKey returns a secondary index key for package lookup.
func indexPkgKey(branch, pkg, id string) []byte {
	return []byte(fmt.Sprintf("%s%s:%s:%s", prefixIdxPkg, branch, pkg, id))
}

// indexEdgeKey returns a secondary index key for forward edge lookup.
func indexEdgeKey(branch, sourceID string, edgeType graph.EdgeType, edgeID string) []byte {
	return []byte(fmt.Sprintf("%s%s:%s:%s:%s", prefixIdxEdge, branch, sourceID, edgeType, edgeID))
}

// indexReverseEdgeKey returns a secondary index key for reverse edge lookup.
func indexReverseEdgeKey(branch, targetID string, edgeType graph.EdgeType, edgeID string) []byte {
	return []byte(fmt.Sprintf("%s%s:%s:%s:%s", prefixIdxReverseEdge, branch, targetID, edgeType, edgeID))
}

// indexRoleKey returns a secondary index key for architectural role lookup.
func indexRoleKey(branch, role, id string) []byte {
	return []byte(fmt.Sprintf("%s%s:%s:%s", prefixIdxRole, branch, role, id))
}

// nodeArchRole extracts the architectural role from a node's properties.
func nodeArchRole(n *graph.Node) string {
	if n.Properties == nil {
		return ""
	}
	return n.Properties[graph.PropArchRole]
}

func (s *BranchStore) AddNode(_ context.Context, node *graph.Node) error {
	b := s.writeBranch
	data, err := json.Marshal(node)
	if err != nil {
		return fmt.Errorf("marshal node: %w", err)
	}
	return s.updateTracked(func(txn *badger.Txn) error {
		var changes []fileMutation
		if old, err := getNodeInTxn(txn, b, node.ID); err == nil {
			if err := removeFileEntries(txn, b, old.FilePath, old.ID, func(k []byte) { changes = append(changes, fileMutation{key: k, remove: true}) }); err != nil {
				return err
			}
		}
		if err := putNodeEntries(b, node, func(k, v []byte) { changes = append(changes, fileMutation{key: k, value: v}) }); err != nil {
			return err
		}
		for _, m := range changes {
			if err := m.apply(txn); err != nil {
				return err
			}
		}
		if err := (fileMutation{key: nodeKey(b, node.ID), value: data}).apply(txn); err != nil {
			return err
		}
		if err := txn.Set(indexTypeKey(b, node.Type, node.ID), nil); err != nil {
			return err
		}
		if node.FilePath != "" {
			if err := txn.Set(indexFileKey(b, node.FilePath, node.ID), nil); err != nil {
				return err
			}
		}
		if node.Package != "" {
			if err := txn.Set(indexPkgKey(b, node.Package, node.ID), nil); err != nil {
				return err
			}
		}
		if role := nodeArchRole(node); role != "" {
			if err := txn.Set(indexRoleKey(b, role, node.ID), nil); err != nil {
				return err
			}
		}
		return nil
	}, fileMutation{key: nodeKey(b, node.ID), value: data})
}

func (s *BranchStore) UpdateNode(_ context.Context, node *graph.Node) error {
	b := s.writeBranch
	data, err := json.Marshal(node)
	if err != nil {
		return fmt.Errorf("marshal node: %w", err)
	}
	return s.updateTracked(func(txn *badger.Txn) error {
		// Read existing node to clean up old indexes if fields changed.
		old, err := getNodeInTxn(txn, b, node.ID)
		if err != nil {
			return fmt.Errorf("get existing node for update: %w", err)
		}
		// Remove stale indexes.
		if old.Type != node.Type {
			_ = txn.Delete(indexTypeKey(b, old.Type, old.ID))
		}
		if old.FilePath != node.FilePath && old.FilePath != "" {
			_ = txn.Delete(indexFileKey(b, old.FilePath, old.ID))
		}
		if old.Package != node.Package && old.Package != "" {
			_ = txn.Delete(indexPkgKey(b, old.Package, old.ID))
		}
		if oldRole := nodeArchRole(old); oldRole != "" && oldRole != nodeArchRole(node) {
			_ = txn.Delete(indexRoleKey(b, oldRole, old.ID))
		}
		// Write new data and indexes.
		if err := (fileMutation{key: nodeKey(b, node.ID), value: data}).apply(txn); err != nil {
			return err
		}
		if err := txn.Set(indexTypeKey(b, node.Type, node.ID), nil); err != nil {
			return err
		}
		if node.FilePath != "" {
			if err := txn.Set(indexFileKey(b, node.FilePath, node.ID), nil); err != nil {
				return err
			}
		}
		if node.Package != "" {
			if err := txn.Set(indexPkgKey(b, node.Package, node.ID), nil); err != nil {
				return err
			}
		}
		if role := nodeArchRole(node); role != "" {
			if err := txn.Set(indexRoleKey(b, role, node.ID), nil); err != nil {
				return err
			}
		}
		return nil
	}, fileMutation{key: nodeKey(b, node.ID), value: data})
}

func (s *BranchStore) DeleteNode(_ context.Context, id string) error {
	b := s.writeBranch
	return s.updateTracked(func(txn *badger.Txn) error {
		return deleteNodeInTxn(txn, b, id)
	}, fileMutation{key: nodeKey(b, id), remove: true})
}

// deleteNodeInTxn removes a node and all its edges within a transaction.
func deleteNodeInTxn(txn *badger.Txn, branch, id string) error {
	node, err := getNodeInTxn(txn, branch, id)
	if err != nil {
		return err
	}
	var indexErr error
	if err := removeFileEntries(txn, branch, node.FilePath, id, func(key []byte) {
		if indexErr == nil {
			indexErr = txn.Delete(key)
		}
	}); err != nil {
		return err
	}
	if indexErr != nil {
		return indexErr
	}
	// Delete forward edges (this node as source).
	edgeIDs, err := scanIndexPrefix(txn, []byte(fmt.Sprintf("%s%s:%s:", prefixIdxEdge, branch, id)))
	if err != nil {
		return err
	}
	for _, eid := range edgeIDs {
		if err := deleteEdgeInTxn(txn, branch, eid); err != nil {
			return err
		}
	}
	// Delete reverse edges (this node as target).
	redgeIDs, err := scanIndexPrefix(txn, []byte(fmt.Sprintf("%s%s:%s:", prefixIdxReverseEdge, branch, id)))
	if err != nil {
		return err
	}
	for _, eid := range redgeIDs {
		if err := deleteEdgeInTxn(txn, branch, eid); err != nil {
			return err
		}
	}
	// Delete indexes.
	_ = txn.Delete(indexTypeKey(branch, node.Type, id))
	if node.FilePath != "" {
		_ = txn.Delete(indexFileKey(branch, node.FilePath, id))
	}
	if node.Package != "" {
		_ = txn.Delete(indexPkgKey(branch, node.Package, id))
	}
	if role := nodeArchRole(node); role != "" {
		_ = txn.Delete(indexRoleKey(branch, role, id))
	}
	// Delete the node itself.
	return (fileMutation{key: nodeKey(branch, id), remove: true}).apply(txn)
}

func (s *BranchStore) GetNode(ctx context.Context, id string) (*graph.Node, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, err
	}
	if v != nil {
		return v.node(ctx, id)
	}
	var node *graph.Node
	err = s.read(ctx, func(txn *badger.Txn) error {
		for _, branch := range s.readBranches {
			observeLookup(ctx, branch)
			n, err := getNodeInTxn(txn, branch, id)
			if err == nil {
				tagNodeSource(n, branch)
				node = n
				return nil
			}
		}
		return fmt.Errorf("get node %s: not found in any branch", id)
	})
	return node, err
}

func getNodeInTxn(txn *badger.Txn, branch, id string) (*graph.Node, error) {
	item, err := txn.Get(nodeKey(branch, id))
	if err != nil {
		return nil, fmt.Errorf("get node %s: %w", id, err)
	}
	var node graph.Node
	err = item.Value(func(val []byte) error {
		return json.Unmarshal(val, &node)
	})
	if err != nil {
		return nil, fmt.Errorf("unmarshal node %s: %w", id, err)
	}
	return &node, nil
}

func (s *BranchStore) QueryNodes(ctx context.Context, filter graph.NodeFilter) ([]*graph.Node, error) {
	ready, err := s.indexReady(ctx, lookupSchemaKey)
	if err != nil {
		return nil, err
	}
	if kind, value, match := layers.LookupFilter(filter); ready && kind != "" {
		nodes, err := s.lookupNodes(ctx, kind, value, match, func(n *graph.Node) bool { return graph.Matches(n, filter) })
		if err != nil {
			return nil, err
		}
		var out []*graph.Node
		for _, n := range nodes {
			if graph.Matches(n, filter) {
				out = append(out, n)
			}
		}
		return out, nil
	}
	ctx, done := s.snapshotContext(ctx)
	defer done()
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, err
	}
	if v != nil {
		return v.nodes(ctx, filter)
	}
	seen := make(map[string]struct{})
	var results []*graph.Node

	for _, branch := range s.readBranches {
		var nodeIDs []string
		var useFullScan bool

		err := s.read(ctx, func(txn *badger.Txn) error {
			switch {
			case filter.FilePath != "":
				ids, err := scanIndexPrefix(txn, []byte(fmt.Sprintf("%s%s:%s:", prefixIdxFile, branch, filter.FilePath)))
				if err != nil {
					return err
				}
				nodeIDs = ids
			case filter.Type != "":
				ids, err := scanIndexPrefix(txn, []byte(fmt.Sprintf("%s%s:%s:", prefixIdxType, branch, filter.Type)))
				if err != nil {
					return err
				}
				nodeIDs = ids
			case filter.Package != "":
				ids, err := scanIndexPrefix(txn, []byte(fmt.Sprintf("%s%s:%s:", prefixIdxPkg, branch, filter.Package)))
				if err != nil {
					return err
				}
				nodeIDs = ids
			default:
				useFullScan = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}

		err = s.read(ctx, func(txn *badger.Txn) error {
			if useFullScan {
				return scanBranchNodes(txn, branch, func(node *graph.Node) bool {
					observeLookup(ctx, branch)
					if _, ok := seen[node.ID]; ok {
						return true // skip, earlier branch already has this ID
					}
					if graph.Matches(node, filter) {
						seen[node.ID] = struct{}{}
						tagNodeSource(node, branch)
						results = append(results, node)
					}
					return true
				})
			}
			for _, id := range nodeIDs {
				if _, ok := seen[id]; ok {
					continue
				}
				node, err := getNodeInTxn(txn, branch, id)
				if err != nil {
					continue // index entry for deleted node; skip
				}
				if graph.Matches(node, filter) {
					seen[id] = struct{}{}
					tagNodeSource(node, branch)
					results = append(results, node)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (s *BranchStore) AddEdge(_ context.Context, edge *graph.Edge) error {
	b := s.writeBranch
	if edge == nil {
		return fmt.Errorf("add edge: nil edge")
	}
	return s.updateTracked(func(txn *badger.Txn) error {
		owner := ""
		if source, err := getNodeFromBranches(txn, s.readBranches, edge.SourceID); err == nil {
			owner = source.FilePath
		}
		edge := edgeWithOwner(edge, owner)
		if err := validateIndexComponents(b, edge.ID, edge.Properties[PropOwnerPath]); err != nil {
			return err
		}
		data, err := json.Marshal(edge)
		if err != nil {
			return fmt.Errorf("marshal edge: %w", err)
		}
		if old, err := getEdgeInTxn(txn, b, edge.ID); err == nil {
			if err := txn.Delete(indexEdgeKey(b, old.SourceID, old.Type, old.ID)); err != nil {
				return err
			}
			if err := txn.Delete(indexReverseEdgeKey(b, old.TargetID, old.Type, old.ID)); err != nil {
				return err
			}
			if path := old.Properties[PropOwnerPath]; path != "" {
				if err := txn.Delete(fileIndexKey(prefixOwner, b, path, old.ID)); err != nil {
					return err
				}
			}
		}
		if err := (fileMutation{key: edgeKey(b, edge.ID), value: data}).apply(txn); err != nil {
			return err
		}
		if err := txn.Set(indexEdgeKey(b, edge.SourceID, edge.Type, edge.ID), nil); err != nil {
			return err
		}
		if err := txn.Set(indexReverseEdgeKey(b, edge.TargetID, edge.Type, edge.ID), nil); err != nil {
			return err
		}
		if path := edge.Properties[PropOwnerPath]; path != "" {
			return txn.Set(fileIndexKey(prefixOwner, b, path, edge.ID), nil)
		}
		return nil
	})
}

func (s *BranchStore) DeleteEdge(_ context.Context, id string) error {
	b := s.writeBranch
	return s.updateTracked(func(txn *badger.Txn) error {
		return deleteEdgeInTxn(txn, b, id)
	})
}

func deleteEdgeInTxn(txn *badger.Txn, branch, id string) error {
	item, err := txn.Get(edgeKey(branch, id))
	if err != nil {
		return fmt.Errorf("get edge %s: %w", id, err)
	}
	var edge graph.Edge
	err = item.Value(func(val []byte) error {
		return json.Unmarshal(val, &edge)
	})
	if err != nil {
		return fmt.Errorf("unmarshal edge %s: %w", id, err)
	}
	_ = txn.Delete(indexEdgeKey(branch, edge.SourceID, edge.Type, edge.ID))
	_ = txn.Delete(indexReverseEdgeKey(branch, edge.TargetID, edge.Type, edge.ID))
	if owner := edge.Properties[PropOwnerPath]; owner != "" {
		if err := txn.Delete(fileIndexKey(prefixOwner, branch, owner, id)); err != nil {
			return err
		}
	}
	return (fileMutation{key: edgeKey(branch, id), remove: true}).apply(txn)
}

func (s *BranchStore) GetEdges(ctx context.Context, nodeID string, edgeType graph.EdgeType) ([]*graph.Edge, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, err
	}
	if v != nil {
		return v.edges(ctx, nodeID, edgeType)
	}
	seen := make(map[string]struct{})
	var results []*graph.Edge

	err = s.read(ctx, func(txn *badger.Txn) error {
		for _, branch := range s.readBranches {
			fwdPrefix := buildEdgeIndexPrefix(prefixIdxEdge, branch, nodeID, edgeType)
			fwdIDs, err := scanIndexPrefix(txn, fwdPrefix)
			if err != nil {
				return err
			}
			revPrefix := buildEdgeIndexPrefix(prefixIdxReverseEdge, branch, nodeID, edgeType)
			revIDs, err := scanIndexPrefix(txn, revPrefix)
			if err != nil {
				return err
			}
			for _, eid := range append(fwdIDs, revIDs...) {
				if _, ok := seen[eid]; ok {
					continue
				}
				seen[eid] = struct{}{}
				e, err := getEdgeInTxn(txn, branch, eid)
				if err != nil {
					continue
				}
				tagEdgeSource(e, branch)
				results = append(results, e)
			}
		}
		return nil
	})
	return results, err
}

func (s *BranchStore) GetNeighbors(ctx context.Context, nodeID string, edgeType graph.EdgeType, direction graph.Direction) ([]*graph.Node, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, err
	}
	if v != nil {
		edges, err := v.edges(ctx, nodeID, edgeType)
		if err != nil {
			return nil, err
		}
		var out []*graph.Node
		seen := map[string]bool{}
		for _, e := range edges {
			var ids []string
			if e.SourceID == nodeID && (direction == graph.Outgoing || direction == graph.Both) {
				ids = append(ids, e.TargetID)
			}
			if e.TargetID == nodeID && (direction == graph.Incoming || direction == graph.Both) {
				ids = append(ids, e.SourceID)
			}
			for _, id := range ids {
				if seen[id] {
					continue
				}
				seen[id] = true
				n, err := v.node(ctx, id)
				if err == nil {
					out = append(out, n)
				}
			}
		}
		return out, nil
	}
	var results []*graph.Node
	err = s.read(ctx, func(txn *badger.Txn) error {
		seen := make(map[string]struct{})

		for _, branch := range s.readBranches {
			// Outgoing: nodeID is source -> follow forward index -> neighbor is target.
			if direction == graph.Outgoing || direction == graph.Both {
				prefix := buildEdgeIndexPrefix(prefixIdxEdge, branch, nodeID, edgeType)
				edgeIDs, err := scanIndexPrefix(txn, prefix)
				if err != nil {
					return err
				}
				for _, eid := range edgeIDs {
					e, err := getEdgeInTxn(txn, branch, eid)
					if err != nil {
						continue
					}
					if _, ok := seen[e.TargetID]; ok {
						continue
					}
					seen[e.TargetID] = struct{}{}
					n, err := getNodeFromBranches(txn, s.readBranches, e.TargetID)
					if err != nil {
						continue
					}
					results = append(results, n)
				}
			}

			// Incoming: nodeID is target -> follow reverse index -> neighbor is source.
			if direction == graph.Incoming || direction == graph.Both {
				prefix := buildEdgeIndexPrefix(prefixIdxReverseEdge, branch, nodeID, edgeType)
				edgeIDs, err := scanIndexPrefix(txn, prefix)
				if err != nil {
					return err
				}
				for _, eid := range edgeIDs {
					e, err := getEdgeInTxn(txn, branch, eid)
					if err != nil {
						continue
					}
					if _, ok := seen[e.SourceID]; ok {
						continue
					}
					seen[e.SourceID] = struct{}{}
					n, err := getNodeFromBranches(txn, s.readBranches, e.SourceID)
					if err != nil {
						continue
					}
					results = append(results, n)
				}
			}
		}

		return nil
	})
	return results, err
}

// getNodeFromBranches tries to get a node from the first available branch.
func getNodeFromBranches(txn *badger.Txn, branches []string, id string) (*graph.Node, error) {
	for _, b := range branches {
		n, err := getNodeInTxn(txn, b, id)
		if err == nil {
			tagNodeSource(n, b)
			return n, nil
		}
	}
	return nil, fmt.Errorf("node %s not found in any branch", id)
}

func (s *BranchStore) DeleteByFile(ctx context.Context, filePath string) error {
	return s.ReplaceFile(ctx, filePath, nil, nil)
}

func (s *BranchStore) Stats(ctx context.Context) (*graph.GraphStats, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, err
	}
	stats := &graph.GraphStats{
		NodesByType: make(map[graph.NodeType]int64),
		EdgesByType: make(map[graph.EdgeType]int64),
	}
	if v != nil {
		nodes, err := v.nodes(ctx, graph.NodeFilter{})
		if err != nil {
			return nil, err
		}
		visible := make(map[string]bool, len(nodes))
		for _, n := range nodes {
			visible[n.ID] = true
		}
		// Stats owns these decoded nodes and never returns them. Reuse them
		// for subsequent reads of this snapshot, returning copies to callers.
		if snapshot, ok := ctx.Value(snapshotKey{}).(snapshotTxn); ok && snapshot.db == s.db {
			snapshot.nodes[v] = nodes
		}
		edges, err := v.edgesWithNodes(ctx, "", "", visible)
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			stats.NodeCount++
			stats.NodesByType[n.Type]++
		}
		for _, e := range edges {
			stats.EdgeCount++
			stats.EdgesByType[e.Type]++
		}
		return stats, nil
	}
	seenNodes := make(map[string]struct{})
	seenEdges := make(map[string]struct{})

	err = s.read(ctx, func(txn *badger.Txn) error {
		for _, branch := range s.readBranches {
			// Count nodes.
			if err := scanBranchNodes(txn, branch, func(node *graph.Node) bool {
				if _, ok := seenNodes[node.ID]; ok {
					return true
				}
				seenNodes[node.ID] = struct{}{}
				stats.NodeCount++
				stats.NodesByType[node.Type]++
				return true
			}); err != nil {
				return err
			}
			// Count edges.
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = true
			edgePrefix := []byte(prefixEdge + branch + ":")
			opts.Prefix = edgePrefix
			it := txn.NewIterator(opts)
			defer it.Close()
			for it.Seek(edgePrefix); it.Valid(); it.Next() {
				item := it.Item()
				var edge graph.Edge
				err := item.Value(func(val []byte) error {
					return json.Unmarshal(val, &edge)
				})
				if err != nil {
					continue
				}
				if _, ok := seenEdges[edge.ID]; ok {
					continue
				}
				seenEdges[edge.ID] = struct{}{}
				stats.EdgeCount++
				stats.EdgesByType[edge.Type]++
			}
		}
		return nil
	})
	return stats, err
}

func (s *BranchStore) Close() error {
	if s.borrowed {
		return nil
	}
	s.closeOnce.Do(func() {
		if s.searchUpgrade != nil {
			s.searchUpgrade.cancel()
			<-s.searchUpgrade.done
		}
		s.closeErr = s.db.Close()
		if s.afterClose != nil {
			s.closeErr = errors.Join(s.closeErr, s.afterClose())
		}
	})
	return s.closeErr
}

// DeleteByBranch removes all keys belonging to the given branch from the DB.
func (s *BranchStore) DeleteByBranch(branch string) error {
	// All key prefixes that contain branch data.
	prefixes := []string{
		prefixNode + branch + ":",
		prefixEdge + branch + ":",
		prefixIdxType + branch + ":",
		prefixIdxFile + branch + ":",
		prefixIdxPkg + branch + ":",
		prefixIdxEdge + branch + ":",
		prefixIdxReverseEdge + branch + ":",
		prefixIdxRole + branch + ":",
		string(fileIndexKey(prefixRef, branch)),
		string(fileIndexKey(prefixSym, branch)),
		string(fileIndexKey(prefixOwner, branch)),
		string(sharedKey("sn", branch)),
		string(sharedKey("sf", branch)),
		string(sharedKey("se", branch)),
		string(sharedKey("ef", branch)),
	}
	for _, prefix := range prefixes {
		if err := s.View(branch, []string{branch}).deleteKeysByPrefix([]byte(prefix)); err != nil {
			return fmt.Errorf("delete branch %s prefix %s: %w", branch, prefix, err)
		}
	}
	return nil
}

// deleteKeysByPrefix removes all keys with the given prefix.
func (s *BranchStore) deleteKeysByPrefix(prefix []byte) error {
	// Collect keys first, then delete in batches.
	var keys [][]byte
	err := s.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = prefix
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(prefix); it.Valid(); it.Next() {
			key := it.Item().KeyCopy(nil)
			keys = append(keys, key)
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Delete in batches to avoid transaction size limits.
	const batchSize = 1000
	for i := 0; i < len(keys); i += batchSize {
		end := i + batchSize
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[i:end]
		err := s.update(func(txn *badger.Txn) error {
			for _, key := range batch {
				if err := (fileMutation{key: key, remove: true}).apply(txn); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// ListBranches discovers physical graph and manifest scopes. This administrative
// inventory is unmasked; it is not a projection of a caller's view stack.
func (s *BranchStore) ListBranches() ([]string, error) {
	branchSet := make(map[string]struct{})
	err := s.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = []byte(prefixNode)
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(opts.Prefix); it.Valid(); it.Next() {
			key := string(it.Item().Key())
			// Key format: n:<branch>:<nodeID>
			rest := key[len(prefixNode):]
			if idx := strings.Index(rest, ":"); idx > 0 {
				branchSet[rest[:idx]] = struct{}{}
			}
		}
		opts.Prefix = []byte("lm\x00")
		manifests := txn.NewIterator(opts)
		defer manifests.Close()
		for manifests.Seek(opts.Prefix); manifests.ValidForPrefix(opts.Prefix); manifests.Next() {
			scope := strings.TrimSuffix(string(manifests.Item().Key()[len(opts.Prefix):]), "\x00")
			if scope != "" && !strings.ContainsRune(scope, 0) {
				branchSet[scope] = struct{}{}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	branches := make([]string, 0, len(branchSet))
	for b := range branchSet {
		branches = append(branches, b)
	}
	return branches, nil
}

// --- helpers ---

// buildEdgeIndexPrefix constructs the prefix for scanning edge indexes.
// If edgeType is empty, it scans all edge types for the given nodeID.
func buildEdgeIndexPrefix(prefix, branch, nodeID string, edgeType graph.EdgeType) []byte {
	if edgeType == "" {
		return []byte(fmt.Sprintf("%s%s:%s:", prefix, branch, nodeID))
	}
	return []byte(fmt.Sprintf("%s%s:%s:%s:", prefix, branch, nodeID, edgeType))
}

// scanIndexPrefix scans all keys with the given prefix and extracts the trailing
// ID segment (the last colon-separated part).
// indexRow is one secondary-index key and the ID it ends in.
type indexRow struct {
	key []byte
	id  string
}

// scanIndexRows is scanIndexPrefix that also returns each row's key, so a
// caller that finds the row's target missing can delete the row itself.
func scanIndexRows(txn *badger.Txn, prefix []byte) []indexRow {
	var rows []indexRow
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false
	opts.Prefix = prefix
	it := txn.NewIterator(opts)
	defer it.Close()
	for it.Seek(prefix); it.Valid(); it.Next() {
		key := it.Item().KeyCopy(nil)
		if idx := bytes.LastIndexByte(key, ':'); idx >= 0 && idx < len(key)-1 {
			rows = append(rows, indexRow{key: key, id: string(key[idx+1:])})
		}
	}
	return rows
}

func scanIndexPrefix(txn *badger.Txn, prefix []byte) ([]string, error) {
	var ids []string
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false
	opts.Prefix = prefix
	it := txn.NewIterator(opts)
	defer it.Close()
	for it.Seek(prefix); it.Valid(); it.Next() {
		key := string(it.Item().Key())
		// The ID is the last segment after the final colon.
		if idx := strings.LastIndex(key, ":"); idx >= 0 && idx < len(key)-1 {
			ids = append(ids, key[idx+1:])
		}
	}
	return ids, nil
}

// scanBranchNodes iterates over all node entries for a specific branch and calls fn for each.
// Return false from fn to stop iteration.
// MinIDPrefix is the shortest node-ID prefix ResolvePrefix accepts. Shorter
// ones match too much of a large graph to be worth scanning for.
const MinIDPrefix = 4

// ResolvePrefix returns up to limit nodes whose ID starts with prefix, across
// the read scopes, so an agent can refer to a node by the first few hex
// characters of its ID rather than all twenty-four. A node present in several
// scopes is returned once, from the first. More than one result means the
// prefix is ambiguous and the caller should ask for more of it.
func (s *BranchStore) ResolvePrefix(ctx context.Context, prefix string, limit int) ([]*graph.Node, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if len(prefix) < MinIDPrefix {
		return nil, fmt.Errorf("an ID prefix needs at least %d characters", MinIDPrefix)
	}
	if limit <= 0 {
		limit = 10
	}
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, err
	}
	if v != nil {
		nodes, err := v.nodes(ctx, graph.NodeFilter{})
		if err != nil {
			return nil, err
		}
		var out []*graph.Node
		for _, n := range nodes {
			if strings.HasPrefix(n.ID, prefix) {
				out = append(out, n)
				if len(out) == limit {
					break
				}
			}
		}
		return out, nil
	}
	seen := make(map[string]bool)
	var out []*graph.Node
	err = s.read(ctx, func(txn *badger.Txn) error {
		for _, branch := range s.readBranches {
			scan := []byte(prefixNode + branch + ":" + prefix)
			opts := badger.DefaultIteratorOptions
			opts.Prefix = scan
			it := txn.NewIterator(opts)
			for it.Seek(scan); it.Valid() && len(out) < limit; it.Next() {
				var node graph.Node
				if err := it.Item().Value(func(val []byte) error {
					return json.Unmarshal(val, &node)
				}); err != nil || seen[node.ID] {
					continue
				}
				seen[node.ID] = true
				tagNodeSource(&node, branch)
				out = append(out, &node)
			}
			it.Close()
			if len(out) >= limit {
				break
			}
		}
		return nil
	})
	return out, err
}

func scanBranchNodes(txn *badger.Txn, branch string, fn func(*graph.Node) bool) error {
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = true
	branchPrefix := []byte(prefixNode + branch + ":")
	opts.Prefix = branchPrefix
	it := txn.NewIterator(opts)
	defer it.Close()
	for it.Seek(branchPrefix); it.Valid(); it.Next() {
		item := it.Item()
		var node graph.Node
		err := item.Value(func(val []byte) error {
			return json.Unmarshal(val, &node)
		})
		if err != nil {
			continue
		}
		if !fn(&node) {
			break
		}
	}
	return nil
}

func getEdgeInTxn(txn *badger.Txn, branch, id string) (*graph.Edge, error) {
	item, err := txn.Get(edgeKey(branch, id))
	if err != nil {
		return nil, fmt.Errorf("get edge %s: %w", id, err)
	}
	var edge graph.Edge
	err = item.Value(func(val []byte) error {
		return json.Unmarshal(val, &edge)
	})
	if err != nil {
		return nil, fmt.Errorf("unmarshal edge %s: %w", id, err)
	}
	return &edge, nil
}

// tagNodeSource sets the PropGraphSource property on a node to indicate
// which branch it came from. Set on reads only, never persisted.
func tagNodeSource(n *graph.Node, source string) {
	if n.Properties == nil {
		n.Properties = make(map[string]string)
	}
	n.Properties[graph.PropGraphSource] = source
}

// tagEdgeSource sets the PropGraphSource property on an edge to indicate
// which branch it came from. Set on reads only, never persisted.
func tagEdgeSource(e *graph.Edge, source string) {
	if e.Properties == nil {
		e.Properties = make(map[string]string)
	}
	e.Properties[graph.PropGraphSource] = source
}
