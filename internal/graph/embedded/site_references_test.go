package embedded

import (
	"context"
	"reflect"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func siteReferenceFixture(t *testing.T, s *BranchStore, scope string) (layers.Manifest, FileIndexEntry) {
	t.Helper()
	path := "p/caller.go"
	m := layers.Manifest{Metadata: layers.Metadata{Scope: scope, RepositoryID: "repo"}, Files: map[string]layers.File{path: {Blob: "blob", ParserVersion: "go/classified-v2", ConfigHash: "cfg"}}}
	want := FileIndexEntry{Name: "M", FilePath: path, NodeID: "caller", Kind: "call", Line: 12, Col: 8, Qual: "r.store", QualKind: "recv_field", ImportPath: "example.org/dep", RecvType: "*dep.T"}
	entry := &parsecache.Entry{FilePath: path, Language: "go", Nodes: []*graph.Node{{ID: "caller", Name: "Caller", Type: graph.NodeFunction, FilePath: path, Language: "go", Package: "p"}}, References: []parsecache.Binding{parsecache.Binding(want)}}
	if err := s.LayerStorage().Cache().Put(context.Background(), layers.CacheKey(m.Metadata, path, m.Files[path]), entry); err != nil {
		t.Fatal(err)
	}
	return m, want
}

func TestMainPublicationPersistsSiteReferencesAtomically(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, want := siteReferenceFixture(t, s, "main")
	batch, err := s.PrepareMain(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Files) != 1 || !reflect.DeepEqual(batch.Files[0].References, []FileIndexEntry{want}) {
		t.Fatalf("lost prepared sidecar: %+v", batch.Files)
	}
	if err = s.Snapshot(ctx, func(old context.Context) error {
		before, e := s.Generation(old)
		if e != nil {
			return e
		}
		if e = s.PublishMain(ctx, batch); e != nil {
			return e
		}
		after, e := s.Generation(ctx)
		if e != nil {
			return e
		}
		if after != before+1 {
			t.Fatalf("reference publication used a separate generation: %d -> %d", before, after)
		}
		refs, e := s.ReferencesTo(old, want.Name)
		if e != nil {
			return e
		}
		if len(refs) != 0 {
			t.Fatalf("old snapshot sees new references: %+v", refs)
		}
		refs, e = s.ReferencesTo(ctx, want.Name)
		if e != nil {
			return e
		}
		if !reflect.DeepEqual(refs, []FileIndexEntry{want}) {
			t.Fatalf("published references: %+v", refs)
		}
		n, e := s.GetNode(ctx, want.NodeID)
		if e != nil {
			return e
		}
		if _, ok := n.Properties["call_sites"]; ok {
			t.Fatal("site sidecar changed graph node properties")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = s.Snapshot(ctx, func(old context.Context) error {
		if e := s.PublishMain(ctx, MainBatch{Files: []FileReplacement{{Path: want.FilePath}}}); e != nil {
			return e
		}
		before, e := s.ReferencesTo(old, want.Name)
		if e != nil {
			return e
		}
		after, e := s.ReferencesTo(ctx, want.Name)
		if e != nil {
			return e
		}
		if len(before) != 1 || len(after) != 0 {
			t.Fatalf("deletion not atomic: old=%+v new=%+v", before, after)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBranchReferencesKeepAllBindingFields(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, want := siteReferenceFixture(t, s, "feature")
	manifests := layers.NewStore(s.LayerStorage())
	if _, err = manifests.Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	branch := s.View("feature", []string{"feature", "main"})
	refs, err := branch.FileReferences(ctx, want.FilePath)
	if err != nil || !reflect.DeepEqual(refs, []FileIndexEntry{want}) {
		t.Fatalf("public layer references: %+v %v", refs, err)
	}
	if err = branch.Snapshot(ctx, func(snapshot context.Context) error {
		view, e := branch.layerView(snapshot)
		if e != nil {
			return e
		}
		refs, e := view.resolverView().FileReferences(snapshot, want.FilePath)
		if e != nil {
			return e
		}
		if !reflect.DeepEqual(refs, []FileIndexEntry{want}) {
			t.Fatalf("resolver discarded binding fields: %+v", refs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := manifests.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	current.Files[want.FilePath] = layers.File{Deleted: true}
	if _, err = manifests.Replace(ctx, current, current.Generation); err != nil {
		t.Fatal(err)
	}
	refs, err = branch.FileReferences(ctx, want.FilePath)
	if err != nil || len(refs) != 0 {
		t.Fatalf("deleted branch file left site rows: %+v %v", refs, err)
	}
}

func TestInvalidReferenceSidecarDoesNotPublishGraph(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, want := siteReferenceFixture(t, s, "main")
	batch, err := s.PrepareMain(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	batch.Files[0].References[0].FilePath = "different.go"
	if err = s.PublishMain(ctx, batch); err == nil {
		t.Fatal("accepted foreign file reference")
	}
	if _, err = s.GetNode(ctx, want.NodeID); err == nil {
		t.Fatal("invalid reference partially published nodes")
	}
	refs, err := s.ReferencesTo(ctx, want.Name)
	if err != nil || len(refs) != 0 {
		t.Fatalf("invalid reference partially published indexes: %+v %v", refs, err)
	}
}
