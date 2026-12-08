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
	"sync"
	"time"
)

type Handler func(context.Context, Request) (Response, error)
type Server struct {
	lock     *Lock
	listener net.Listener
	socket   string
	cancel   context.CancelFunc
	done     chan struct{}
	once     sync.Once
}
type endpoint struct {
	Version int    `json:"version"`
	Socket  string `json:"socket"`
}

// Serve takes ownership of lock on success only. The caller opens its handles
// under that lock before publishing the socket and closes them after Close.
func Serve(parent context.Context, lock *Lock, configDir string, handler Handler) (*Server, error) {
	if lock == nil || handler == nil {
		return nil, errors.New("owner lock and handler required")
	}
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return nil, err
	}
	socket, err := filepath.Abs(filepath.Join(configDir, "codeeagle.sock"))
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("socket path is not a socket: %s", socket)
		}
		if conn, err := net.DialTimeout("unix", socket, 100*time.Millisecond); err == nil {
			conn.Close()
			return nil, ErrOwned
		}
		if err := os.Remove(socket); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	data, err := json.Marshal(endpoint{Version: Version, Socket: socket})
	if err != nil {
		listener.Close()
		return nil, err
	}
	// The advisory lock serializes endpoint publication and replacement.
	if err := os.WriteFile(filepath.Join(lock.Path, "daemon.json"), data, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	s := &Server{lock: lock, listener: listener, socket: socket, cancel: cancel, done: make(chan struct{})}
	go s.run(ctx, handler)
	return s, nil
}

func (s *Server) run(ctx context.Context, handler Handler) {
	defer close(s.done)
	stop := context.AfterFunc(ctx, func() { s.listener.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, 128)
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
		default:
			conn.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
			var req Request
			err := json.NewDecoder(io.LimitReader(conn, MaxMessageBytes)).Decode(&req)
			response := Response{Version: Version}
			if err == nil && req.Version != Version {
				err = fmt.Errorf("unsupported protocol version %d (want %d)", req.Version, Version)
			}
			if err == nil {
				response, err = callHandler(ctx, handler, req)
				response.Version = Version
			}
			if err != nil {
				response.Error = err.Error()
			}
			_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
			_ = json.NewEncoder(conn).Encode(response)
		}()
	}
}
func callHandler(ctx context.Context, h Handler, r Request) (response Response, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("daemon handler panicked: %v", recovered)
		}
	}()
	return h(ctx, r)
}

// Close drains requests and removes discovery state but keeps the lock held.
// Release closes owned DB handles first, then releases the lock.
func (s *Server) Close() error {
	s.once.Do(func() {
		s.cancel()
		s.listener.Close()
		<-s.done
		_ = os.Remove(filepath.Join(s.lock.Path, "daemon.json"))
	})
	return nil
}
func (s *Server) Release() error { s.Close(); return s.lock.Close() }
