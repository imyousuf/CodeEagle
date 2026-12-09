package gitutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
)

// RawChange retains full object IDs and modes. Path is the destination name;
// OldPath differs for renames/copies. Missing sides have zero OIDs and modes.
// Gitlinks (160000) point to commits, not blobs, and callers must handle them
// separately. Paths preserve Git's bytes, including whitespace and non-UTF8.
type RawChange struct{ OldPath, Path, OldOID, NewOID, OldMode, NewMode, Status string }

func resolveDiffTree(ctx context.Context, repoPath, revision string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "--no-replace-objects", "rev-parse", "--verify", "--end-of-options", revision+"^{tree}")
	cmd.Dir = repoPath
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("resolve diff tree: %w", err)
	}
	oid := strings.TrimSpace(string(out))
	if !validOID(oid) {
		return "", errors.New("git returned invalid tree object ID")
	}
	return oid, nil
}

// RawDiff compares two committed trees (or revisions resolving to trees).
// Resolve first, then pass only full OIDs to diff: caller refs cannot become
// options/ranges/pathspecs. No checkout, index refresh or external diff runs.
func RawDiff(ctx context.Context, repoPath, base, head string) ([]RawChange, error) {
	old, err := resolveDiffTree(ctx, repoPath, base)
	if err != nil {
		return nil, err
	}
	next, err := resolveDiffTree(ctx, repoPath, head)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "--no-replace-objects", "diff", "--raw", "-z", "--no-abbrev", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", "--find-renames", old, next, "--")
	cmd.Dir = repoPath
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("git raw diff: %w", err)
	}
	return parseRawDiff(out)
}
func parseRawDiff(data []byte) ([]RawChange, error) {
	var out []RawChange
	field := func() (string, error) {
		i := bytes.IndexByte(data, 0)
		if i < 0 {
			return "", errors.New("truncated git raw diff")
		}
		s := string(data[:i])
		data = data[i+1:]
		return s, nil
	}
	for len(data) > 0 {
		header, err := field()
		if err != nil {
			return nil, err
		}
		parts := strings.Fields(header)
		if len(parts) != 5 || !strings.HasPrefix(parts[0], ":") {
			return nil, errors.New("invalid git raw diff header")
		}
		oldMode, newMode := strings.TrimPrefix(parts[0], ":"), parts[1]
		for _, mode := range []string{oldMode, newMode} {
			if len(mode) != 6 {
				return nil, errors.New("invalid git raw diff mode")
			}
			if _, err := strconv.ParseUint(mode, 8, 32); err != nil {
				return nil, errors.New("invalid git raw diff mode")
			}
		}
		if !validOID(parts[2]) || !validOID(parts[3]) || len(parts[2]) != len(parts[3]) {
			return nil, errors.New("invalid git raw diff object ID")
		}
		status := parts[4]
		if len(status) == 0 || !strings.ContainsRune("ACDMRTUXB", rune(status[0])) {
			return nil, errors.New("invalid git raw diff status")
		}
		if len(status) > 1 {
			score, err := strconv.Atoi(status[1:])
			if err != nil || score < 0 || score > 100 {
				return nil, errors.New("invalid git raw diff score")
			}
		}
		path, err := field()
		if err != nil {
			return nil, err
		}
		if path == "" {
			return nil, errors.New("empty git raw diff path")
		}
		c := RawChange{OldMode: oldMode, NewMode: newMode, OldOID: parts[2], NewOID: parts[3], Status: status, OldPath: path, Path: path}
		if status[0] == 'R' || status[0] == 'C' {
			c.Path, err = field()
			if err != nil {
				return nil, err
			}
			if c.Path == "" {
				return nil, errors.New("empty git raw diff destination")
			}
		}
		out = append(out, c)
	}
	return out, nil
}
