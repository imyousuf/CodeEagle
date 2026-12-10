package embedded

import (
	"context"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestMainBackupExcludesLayersAndJobs(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.AddNode(ctx, &graph.Node{ID: "main-node", Type: graph.NodeFunction, Name: "Main"}); err != nil {
		t.Fatal(err)
	}
	if err = s.View("feature", []string{"feature"}).AddNode(ctx, &graph.Node{ID: "branch-node", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	ms, err := layers.InventoryMutations(layers.MainState{RepositoryID: "repo", Scope: "main", HeadCommit: "commit"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = s.db.Update(func(txn *badger.Txn) error {
		for _, m := range ms {
			if e := txn.Set(m.Key, m.Value); e != nil {
				return e
			}
		}
		return txn.Set([]byte("job\x00private"), []byte("private"))
	})
	if err != nil {
		t.Fatal(err)
	}
	records := map[string][]byte{}
	changed := false
	state, err := s.BackupMain(ctx, "repo", func(k, v []byte) error {
		records[string(k)] = append([]byte(nil), v...)
		if !changed {
			changed = true
			return s.AddNode(ctx, &graph.Node{ID: "main-node", Type: graph.NodeFunction, Name: "ChangedDuringExport"})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.HeadCommit != "commit" {
		t.Fatal(state)
	}
	if records["n:main:main-node"] == nil || records["generation\x00main\x00"] == nil {
		t.Fatal("missing main graph/generation")
	}
	if records["n:feature:branch-node"] != nil || records["job\x00private"] != nil {
		t.Fatal("private state exported")
	}
	dst, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	err = dst.RestoreMainRecords(ctx, func(set func([]byte, []byte) error) error {
		for k, v := range records {
			if e := set([]byte(k), v); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	node, err := dst.GetNode(ctx, "main-node")
	if err != nil || node.Name != "Main" {
		t.Fatalf("restored node %+v %v", node, err)
	}
	nodes, err := dst.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFunction})
	if err != nil || len(nodes) != 1 || nodes[0].Name != "Main" {
		t.Fatalf("restored type lookup %+v %v", nodes, err)
	}
	candidates, err := dst.KeywordCandidates(ctx, []string{"main"})
	if err != nil || candidates.Scanned != 1 || len(candidates.Names) != 1 {
		t.Fatalf("restored candidates %+v %v", candidates, err)
	}
}
