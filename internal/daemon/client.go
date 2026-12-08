package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"
)

type Client struct{ Socket string }

func Discover(database string) (*Client, error) {
	path, err := CanonicalDatabase(database)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(path, "daemon.json"))
	if err != nil {
		return nil, err
	}
	var e endpoint
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, err
	}
	if e.Version != Version {
		return nil, fmt.Errorf("unsupported daemon version %d", e.Version)
	}
	if !filepath.IsAbs(e.Socket) {
		return nil, errors.New("invalid daemon socket path")
	}
	return &Client{Socket: e.Socket}, nil
}
func (c *Client) Call(ctx context.Context, req Request) (Response, error) {
	var result Response
	if req.Version == 0 {
		req.Version = Version
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return result, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return result, err
	}
	if err := json.NewDecoder(io.LimitReader(conn, MaxMessageBytes)).Decode(&result); err != nil {
		return result, err
	}
	if result.Version != Version {
		return result, fmt.Errorf("unsupported response version %d", result.Version)
	}
	if result.Error != "" {
		return result, errors.New(result.Error)
	}
	return result, nil
}

// ConnectOrLock routes writes to a live daemon or acquires an exclusive lease.
func ConnectOrLock(ctx context.Context, database string) (*Client, *Lock, error) {
	return connectOrLock(ctx, database, TryLock)
}

// ConnectOrReadLock routes reads to a live daemon or acquires a shared lease.
// Discovery, handshake and retries together are bounded by LockWait.
func ConnectOrReadLock(ctx context.Context, database string) (*Client, *Lock, error) {
	return connectOrLock(ctx, database, TryReadLock)
}

func connectOrLock(ctx context.Context, database string, acquire func(string) (*Lock, error)) (*Client, *Lock, error) {
	ctx, cancel := context.WithTimeout(ctx, LockWait)
	defer cancel()
	var last error
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, errors.Join(ErrOwned, last, err)
		}
		// Prefer a registered live owner before attempting direct fallback. A stale
		// record cannot authorize a direct open: acquiring the lease is mandatory.
		if client, err := Discover(database); err == nil {
			probe, stop := context.WithTimeout(ctx, 250*time.Millisecond)
			_, err = client.Call(probe, Request{Operation: "ping"})
			stop()
			if err == nil {
				return client, nil, nil
			}
			last = err
		} else {
			last = err
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, errors.Join(ErrOwned, last, err)
		}
		lock, err := acquire(database)
		if err == nil {
			return nil, lock, nil
		}
		if !errors.Is(err, ErrOwned) {
			return nil, nil, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, errors.Join(ErrOwned, last, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}
