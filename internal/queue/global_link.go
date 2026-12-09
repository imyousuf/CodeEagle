package queue

import (
	"crypto/sha256"
	"fmt"
)

// QueueGlobalLink coalesces global deterministic maintenance per write scope.
// Single-process graph writers enqueue; the explicit link command drains it.
func (s *Store) QueueGlobalLink(scope string) error {
	id := fmt.Sprintf("global-link-%x", sha256.Sum256([]byte(scope)))
	old, err := s.GetJob(id)
	if err != nil {
		return err
	}
	if old != nil {
		if old.Status == StatusPending {
			return nil
		}
		return s.Requeue(id)
	}
	return s.Enqueue(&Job{ID: id, Type: JobGlobalLink, Scope: scope, Priority: 50, MaxRetries: 3})
}
