package embedded

import (
	"context"
	"encoding/json"
	"maps"
	"sort"
	"strings"
	"sync"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type NodeChange struct {
	Scope      string
	Generation uint64
	Reset      bool
	Upserts    []*graph.Node
	Deleted    []string
}
type notifications struct {
	write     sync.Mutex
	mu        sync.Mutex
	next      uint64
	listeners map[uint64]func(NodeChange)
}

func newNotifications() *notifications {
	return &notifications{listeners: map[uint64]func(NodeChange){}}
}

// OnCommitted observes this handle and all its views. Callbacks run in commit
// order after commit, must be quick, and must not initiate writes to this DB.
func (s *BranchStore) OnCommitted(fn func(NodeChange)) func() {
	n := s.notify
	n.write.Lock()
	n.mu.Lock()
	n.next++
	id := n.next
	n.listeners[id] = fn
	n.mu.Unlock()
	n.write.Unlock()
	return func() { n.mu.Lock(); delete(n.listeners, id); n.mu.Unlock() }
}
func (s *BranchStore) observed() bool {
	if s.notify == nil {
		return false
	}
	s.notify.mu.Lock()
	defer s.notify.mu.Unlock()
	return len(s.notify.listeners) > 0
}

// Internal migration fixtures can construct a borrowed store without a
// notifier. Public constructors always share one notifier across all views.
func (s *BranchStore) lockNotifications() func() {
	if s.notify == nil {
		return func() {}
	}
	s.notify.write.Lock()
	return s.notify.write.Unlock
}
func (s *BranchStore) emit(c NodeChange) {
	n := s.notify
	n.mu.Lock()
	var listeners []func(NodeChange)
	for _, f := range n.listeners {
		listeners = append(listeners, f)
	}
	n.mu.Unlock()
	for _, f := range listeners {
		copy := c
		copy.Deleted = append([]string(nil), c.Deleted...)
		copy.Upserts = make([]*graph.Node, len(c.Upserts))
		for j, n := range c.Upserts {
			node := *n
			node.Properties = maps.Clone(n.Properties)
			node.Metrics = maps.Clone(n.Metrics)
			copy.Upserts[j] = &node
		}
		f(copy)
	}
}
func (s *BranchStore) planChange(txn *badger.Txn, ms []fileMutation) (NodeChange, error) {
	gen, err := readGeneration(txn, s.writeBranch)
	if err != nil {
		return NodeChange{}, err
	}
	c := NodeChange{Scope: s.writeBranch, Generation: gen, Reset: ms == nil}
	final := map[string]fileMutation{}
	prefix := prefixNode + s.writeBranch + ":"
	for _, m := range ms {
		if strings.HasPrefix(string(m.key), prefix) {
			final[string(m.key[len(prefix):])] = m
		}
	}
	var ids []string
	for id := range final {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		m := final[id]
		if m.remove {
			c.Deleted = append(c.Deleted, id)
		} else {
			var node graph.Node
			if err := json.Unmarshal(m.value, &node); err != nil {
				return c, err
			}
			c.Upserts = append(c.Upserts, &node)
		}
	}
	return c, nil
}

// Untracked administrative transactions emit a reset without scanning nodes.
func (s *BranchStore) commitNotified(txn *badger.Txn, ms []fileMutation) error {
	var c NodeChange
	var err error
	observed := s.observed()
	if observed {
		c, err = s.planChange(txn, ms)
		if err != nil {
			return err
		}
	}
	if err := txn.Commit(); err != nil {
		return err
	}
	if observed {
		s.emit(c)
	}
	return nil
}
func (s *BranchStore) ScopeGenerations(ctx context.Context) (map[string]uint64, error) {
	out := map[string]uint64{}
	err := s.read(ctx, func(txn *badger.Txn) error {
		for _, scope := range s.readBranches {
			n, err := readGeneration(txn, scope)
			if err != nil {
				return err
			}
			out[scope] = n
		}
		return nil
	})
	return out, err
}
