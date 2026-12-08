package embedded

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/daemon"
)

func jobKey(view string) []byte { return []byte("job\x00" + view + "\x00") }
func (s *BranchStore) SaveJob(ctx context.Context, state daemon.JobState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.db.Update(func(txn *badger.Txn) error { return txn.Set(jobKey(state.View), data) })
}
func (s *BranchStore) LoadJobs(ctx context.Context) (map[string]daemon.JobState, error) {
	states := map[string]daemon.JobState{}
	err := s.read(ctx, func(txn *badger.Txn) error {
		prefix := []byte("job\x00")
		opts := badger.DefaultIteratorOptions
		opts.Prefix = prefix
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			var state daemon.JobState
			if err := it.Item().Value(func(data []byte) error { return json.Unmarshal(data, &state) }); err != nil {
				return err
			}
			states[state.View] = state
		}
		return nil
	})
	return states, err
}
func (s *BranchStore) Job(ctx context.Context, view string) (daemon.JobState, error) {
	var state daemon.JobState
	err := s.read(ctx, func(txn *badger.Txn) error {
		item, err := txn.Get(jobKey(view))
		if errors.Is(err, badger.ErrKeyNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return item.Value(func(data []byte) error { return json.Unmarshal(data, &state) })
	})
	return state, err
}
