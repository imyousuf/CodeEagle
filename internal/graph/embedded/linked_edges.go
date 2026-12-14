package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// ReplaceLinkedEdges replaces only linker-tagged edges owned by path. Parser
// edges, nodes, incoming edges owned by other files and other scopes survive.
// The complete replacement is atomic; oversized transactions return an error
// without publishing any part of the replacement.
func (s *BranchStore) ReplaceLinkedEdges(ctx context.Context, path string, edges []*graph.Edge) error {
	if err := validateIndexComponents(s.writeBranch, path); err != nil {
		return err
	}
	if path == "" {
		return fmt.Errorf("linked edges require an owner path")
	}
	return s.updateTracked(func(txn *badger.Txn) error {
		ids, err := ownedEdgeIDs(txn, s.writeBranch, path)
		if err != nil {
			return err
		}
		for _, id := range ids {
			e, err := getEdgeInTxn(txn, s.writeBranch, id)
			if errors.Is(err, badger.ErrKeyNotFound) {
				// An owner row left by older code; its edge is already gone.
				if err := txn.Delete(fileIndexKey(prefixOwner, s.writeBranch, path, id)); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if e.Properties["linker_lane"] != "" {
				if err := deleteEdgeInTxn(txn, s.writeBranch, id); err != nil {
					return err
				}
			}
		}
		for _, e := range edges {
			if err := ctx.Err(); err != nil {
				return err
			}
			if e == nil || e.Properties["linker_lane"] == "" {
				return fmt.Errorf("replacement requires linker-tagged edges")
			}
			copy := edgeWithOwner(e, path)
			copy.Properties[PropOwnerPath] = path
			if err := validateIndexComponents(copy.ID); err != nil {
				return err
			}
			// An ID collision must clean its former forward/reverse/owner indexes.
			if _, err := getEdgeInTxn(txn, s.writeBranch, copy.ID); err == nil {
				if err := deleteEdgeInTxn(txn, s.writeBranch, copy.ID); err != nil {
					return err
				}
			}
			data, err := json.Marshal(copy)
			if err != nil {
				return err
			}
			for _, pair := range []struct{ k, v []byte }{{edgeKey(s.writeBranch, copy.ID), data}, {indexEdgeKey(s.writeBranch, copy.SourceID, copy.Type, copy.ID), nil}, {indexReverseEdgeKey(s.writeBranch, copy.TargetID, copy.Type, copy.ID), nil}, {fileIndexKey(prefixOwner, s.writeBranch, path, copy.ID), nil}} {
				if err := (fileMutation{key: pair.k, value: pair.v}).apply(txn); err != nil {
					return err
				}
			}
		}
		return ctx.Err()
	})
}
