package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"strings"
	"time"
)

// One disk snapshot per database/scope stack, replaced as its generation
// changes. The library's stamp is a version token, not filesystem wall time.
func libraryViewKey(ctx context.Context, s *embedded.BranchStore, database string) (string, time.Time, error) {
	generation, err := s.Generation(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(database+"\x00"+strings.Join(s.ReadBranches(), "\x00"))))
	return key, time.Unix(int64(generation), 0), nil
}
