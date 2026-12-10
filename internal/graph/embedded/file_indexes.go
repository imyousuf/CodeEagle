package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

const (
	prefixRef   = "idx:ref\x00"
	prefixSym   = "idx:sym\x00"
	prefixOwner = "idx:eown\x00"
	// PropOwnerPath identifies the source file responsible for an edge.
	PropOwnerPath = "owner_path"
)

// FileIndexEntry retains parser evidence independently of mutable graph node
// properties. Kind is the reference property or the defined symbol's node type.
type FileIndexEntry = linker.FileIndexEntry

// Both directions live in the same family: scope, direction, name/path,
// path/name, node, kind. NUL terminators make prefix scans component-exact.
func fileIndexKey(family string, parts ...string) []byte {
	return []byte(family + strings.Join(parts, "\x00") + "\x00")
}

func entryKeys(family, scope string, e FileIndexEntry) [][]byte {
	kind := e.Kind
	if e.Kind == "call" || e.Kind == "reference" {
		kind += "\x00" + strconv.Itoa(e.Line) + "\x00" + strconv.Itoa(e.Col)
	}
	return [][]byte{
		fileIndexKey(family, scope, "name", e.Name, e.FilePath, e.NodeID, kind),
		fileIndexKey(family, scope, "file", e.FilePath, e.Name, e.NodeID, kind),
	}
}

func visitEntries(txn *badger.Txn, prefix []byte, fn func(FileIndexEntry) error) error {
	opts := badger.DefaultIteratorOptions
	opts.Prefix = prefix
	it := txn.NewIterator(opts)
	defer it.Close()
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		var e FileIndexEntry
		if err := it.Item().Value(func(v []byte) error { return json.Unmarshal(v, &e) }); err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

func nodeEntries(n *graph.Node) (refs, syms []FileIndexEntry) {
	if n.FilePath == "" {
		return
	}
	add := func(dst *[]FileIndexEntry, name, kind string) {
		name = strings.TrimSpace(name)
		if name != "" {
			*dst = append(*dst, FileIndexEntry{Name: name, FilePath: n.FilePath, NodeID: n.ID, Kind: kind, Line: n.Line})
		}
	}
	for _, prop := range []string{"unresolved_calls", "implements", "bases", "extends"} {
		for _, name := range strings.Split(n.Properties[prop], ",") {
			add(&refs, name, prop)
		}
	}
	if n.Type == graph.NodeDependency {
		add(&refs, n.Name, n.Properties["kind"])
		if n.Properties["kind"] == "api_call" {
			add(&refs, n.Properties["path"], "api_call_path")
		}
	}
	switch n.Type {
	case graph.NodeFunction, graph.NodeTestFunction, graph.NodeMethod, graph.NodeClass, graph.NodeStruct, graph.NodeInterface, graph.NodeEnum, graph.NodeType_, graph.NodeConstant, graph.NodeVariable, graph.NodeAPIEndpoint, graph.NodeDBModel:
		add(&syms, n.Name, string(n.Type))
		if n.QualifiedName != n.Name {
			add(&syms, n.QualifiedName, string(n.Type))
		}
		if n.Type == graph.NodeAPIEndpoint {
			add(&syms, n.Properties["path"], "endpoint_path")
		}
	}
	return
}

func validateIndexComponents(parts ...string) error {
	for _, p := range parts {
		if strings.ContainsRune(p, 0) {
			return fmt.Errorf("index component contains NUL")
		}
	}
	return nil
}

func putNodeEntries(scope string, n *graph.Node, set func([]byte, []byte)) error {
	refs, syms := nodeEntries(n)
	for family, entries := range map[string][]FileIndexEntry{prefixRef: refs, prefixSym: syms} {
		if err := putFileEntries(family, scope, entries, set); err != nil {
			return err
		}
	}
	return nil
}

func putFileEntries(family, scope string, entries []FileIndexEntry, set func([]byte, []byte)) error {
	for _, e := range entries {
		if err := validateIndexComponents(scope, e.Name, e.FilePath, e.NodeID, e.Kind); err != nil {
			return err
		}
		data, err := json.Marshal(e)
		if err != nil {
			return err
		}
		for _, key := range entryKeys(family, scope, e) {
			set(key, data)
		}
	}
	return nil
}

func referenceEntries(bindings []parsecache.Binding) []FileIndexEntry {
	if len(bindings) == 0 {
		return nil
	}
	out := make([]FileIndexEntry, len(bindings))
	for i, binding := range bindings {
		out[i] = FileIndexEntry(binding)
	}
	return out
}

func removeFileEntries(txn *badger.Txn, scope, path, nodeID string, del func([]byte)) error {
	for _, family := range []string{prefixRef, prefixSym} {
		if err := visitEntries(txn, fileIndexKey(family, scope, "file", path), func(e FileIndexEntry) error {
			if nodeID == "" || e.NodeID == nodeID {
				for _, key := range entryKeys(family, scope, e) {
					del(key)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func edgeWithOwner(e *graph.Edge, path string) *graph.Edge {
	copy := *e
	copy.Properties = maps.Clone(e.Properties)
	if copy.Properties == nil {
		copy.Properties = map[string]string{}
	}
	if copy.Properties[PropOwnerPath] == "" && path != "" {
		copy.Properties[PropOwnerPath] = path
	}
	return &copy
}

// Dependency-index reads are explicitly write-scope-only. They are intended
// for the linker before ReplaceFile, not overlay query APIs (p3-mask).
func (s *BranchStore) readEntries(ctx context.Context, family, direction, value string) ([]FileIndexEntry, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, err
	}
	if v != nil {
		for _, scope := range v.scopes {
			if scope.name != s.writeBranch || scope.index == nil {
				continue
			}
			var out []FileIndexEntry
			kind := "file"
			if direction == "name" {
				kind = "reference"
				if family == prefixSym {
					kind = "name"
				}
			}
			nodes := scope.index.Lookup(kind, value, nil)
			if direction == "name" && family == prefixSym {
				nodes = append(nodes, scope.index.Lookup("qualified", value, nil)...)
				nodes = append(nodes, scope.index.Lookup("endpoint-path", value, nil)...)
			}
			for _, n := range nodes {
				refs, syms := nodeEntries(n)
				entries := refs
				if family == prefixSym {
					entries = syms
				}
				for _, entry := range entries {
					if (direction == "name" && entry.Name == value) || (direction == "file" && entry.FilePath == value) {
						out = append(out, entry)
					}
				}
			}
			if family == prefixRef {
				bindings := scope.index.References(value)
				if direction == "file" {
					bindings = scope.index.FileReferences(value)
				}
				for _, entry := range referenceEntries(bindings) {
					if (direction == "name" && entry.Name == value) || (direction == "file" && entry.FilePath == value) {
						out = append(out, entry)
					}
				}
			}
			seen := map[FileIndexEntry]bool{}
			unique := out[:0]
			for _, entry := range out {
				if !seen[entry] {
					seen[entry] = true
					unique = append(unique, entry)
				}
			}
			return unique, nil
		}
	}
	if err := validateIndexComponents(s.writeBranch, value); err != nil {
		return nil, err
	}
	var out []FileIndexEntry
	err = s.read(ctx, func(txn *badger.Txn) error {
		return visitEntries(txn, fileIndexKey(family, s.writeBranch, direction, value), func(e FileIndexEntry) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			out = append(out, e)
			return nil
		})
	})
	return out, err
}
func (s *BranchStore) ReferencesTo(ctx context.Context, name string) ([]FileIndexEntry, error) {
	return s.readEntries(ctx, prefixRef, "name", name)
}
func (s *BranchStore) FileReferences(ctx context.Context, path string) ([]FileIndexEntry, error) {
	return s.readEntries(ctx, prefixRef, "file", path)
}
func (s *BranchStore) SymbolsNamed(ctx context.Context, name string) ([]FileIndexEntry, error) {
	return s.readEntries(ctx, prefixSym, "name", name)
}
func (s *BranchStore) DefinedSymbols(ctx context.Context, path string) ([]FileIndexEntry, error) {
	return s.readEntries(ctx, prefixSym, "file", path)
}

func ownedEdgeIDs(txn *badger.Txn, scope, path string) ([]string, error) {
	prefix := fileIndexKey(prefixOwner, scope, path)
	// Owner rows carry the edge ID in the key. Fetching values needlessly
	// schedules Badger prefetch work for every file in a main publication.
	opts := badger.DefaultIteratorOptions
	opts.Prefix = prefix
	opts.PrefetchValues = false
	it := txn.NewIterator(opts)
	defer it.Close()
	var ids []string
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		rest := strings.TrimSuffix(string(it.Item().Key()[len(prefix):]), "\x00")
		ids = append(ids, rest)
	}
	return ids, nil
}
func (s *BranchStore) OwnedEdges(ctx context.Context, path string) ([]*graph.Edge, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	v, err := s.layerView(ctx)
	if err != nil {
		return nil, err
	}
	if v != nil {
		for _, scope := range v.scopes {
			if scope.name == s.writeBranch && scope.index != nil {
				return scope.index.Edges(path), nil
			}
		}
	}
	if err := validateIndexComponents(s.writeBranch, path); err != nil {
		return nil, err
	}
	var out []*graph.Edge
	err = s.read(ctx, func(txn *badger.Txn) error {
		ids, err := ownedEdgeIDs(txn, s.writeBranch, path)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			e, err := getEdgeInTxn(txn, s.writeBranch, id)
			if errors.Is(err, badger.ErrKeyNotFound) {
				continue // a stale owner row; the next replacement removes it
			}
			if err != nil {
				return err
			}
			out = append(out, e)
		}
		return nil
	})
	return out, err
}
