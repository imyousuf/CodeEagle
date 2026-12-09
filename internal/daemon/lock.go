// Package daemon provides the single-owner lock and versioned local transport.
// It deliberately has no dependency on CLI, worker or database implementations.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

var ErrOwned = errors.New("database is owned by another process")

type Lock struct {
	Path string
	file *os.File
	once sync.Once
	err  error
}

func CanonicalDatabase(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0700); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// TryLock owns the canonical database, not the configuration directory.
// Never unlink daemon.lock: doing so would allow two independently locked inodes.
func TryLock(path string) (*Lock, error) {
	return tryLock(path, unix.LOCK_EX)
}

// TryReadLock allows concurrent direct readers, while excluding writers and
// the daemon. The same persistent inode coordinates both lock modes.
func TryReadLock(path string) (*Lock, error) {
	return tryLock(path, unix.LOCK_SH)
}

// LockWait matches the embedded store's OpenWaiting budget without creating
// a dependency from the transport package to the database implementation.
const LockWait = 3 * time.Second

// ReadLock waits for a direct writer to release its lease. Socket-capable
// callers should use ConnectOrReadLock, which also discovers a live owner.
func ReadLock(ctx context.Context, path string) (*Lock, error) {
	return waitLock(ctx, path, TryReadLock)
}

// WriteLock waits out direct readers, as OpenWaiting did for a writer, and
// fails at once only when the wait runs out. A live daemon also holds the
// exclusive lock, so a direct writer waits for it the same way and then
// reports the database as owned.
func WriteLock(ctx context.Context, path string) (*Lock, error) {
	return waitLock(ctx, path, TryLock)
}

func waitLock(ctx context.Context, path string, try func(string) (*Lock, error)) (*Lock, error) {
	ctx, cancel := context.WithTimeout(ctx, LockWait)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(ErrOwned, err)
		}
		lock, err := try(path)
		if !errors.Is(err, ErrOwned) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ErrOwned, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func tryLock(path string, mode int) (*Lock, error) {
	path, err := CanonicalDatabase(path)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(path, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), mode|unix.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrOwned
		}
		return nil, fmt.Errorf("lock database: %w", err)
	}
	return &Lock{Path: path, file: file}, nil
}
func (l *Lock) Close() error {
	l.once.Do(func() { l.err = errors.Join(unix.Flock(int(l.file.Fd()), unix.LOCK_UN), l.file.Close()) })
	return l.err
}
