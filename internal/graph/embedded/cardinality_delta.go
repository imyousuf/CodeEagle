package embedded

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"strings"
)

// The view already identifies the exact layer generations. Include every
// physical generation as well: changed main files can alter which shared
// contributors survive. Cache only the integer delta, never a transaction.
func (v *maskedView) cardinalityDelta(ctx context.Context, build func() (int, error)) (int, error) {
	var key strings.Builder
	if err := v.store.read(ctx, func(txn *badger.Txn) error {
		for _, scope := range v.scopes {
			if scope.index == nil {
				generation, err := readGeneration(txn, scope.name)
				if err != nil {
					return err
				}
				fmt.Fprintf(&key, "%s\x00%d\x00", scope.name, generation)
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	v.cardinalityMu.Lock()
	defer v.cardinalityMu.Unlock()
	if delta, ok := v.cardinality[key.String()]; ok {
		return delta, nil
	}
	delta, err := build()
	if err != nil {
		return 0, err
	}
	if v.cardinality == nil {
		v.cardinality = map[string]int{}
	}
	if len(v.cardinality) >= 8 {
		for old := range v.cardinality {
			delete(v.cardinality, old)
			break
		}
	}
	v.cardinality[key.String()] = delta
	return delta, nil
}
