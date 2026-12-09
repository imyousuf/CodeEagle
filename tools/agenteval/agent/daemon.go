package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	daemonProtocolVersion = 1
	daemonStartTimeout    = 30 * time.Second
	daemonStopTimeout     = 5 * time.Second
	daemonPollInterval    = 50 * time.Millisecond
)

// DaemonHandle represents a CodeEagle worker daemon serving an eval run.
type DaemonHandle struct {
	Socket string
	Reused bool
	cmd    *exec.Cmd
	done   chan error
	logf   *os.File
	once   sync.Once
}

// DaemonSocketPath returns the Unix socket path where the eval index's worker
// listens.
func DaemonSocketPath(p Prepared) string {
	if p.Config != "" {
		return filepath.Join(filepath.Dir(p.Config), "codeeagle.sock")
	}
	if p.Home != "" {
		return filepath.Join(p.Home, "project", ".CodeEagle", "codeeagle.sock")
	}
	return ""
}

func discoverDaemonJSONSocket(home string) string {
	if home == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, "graph", "daemon.json"))
	if err != nil {
		return ""
	}
	var ep struct {
		Version int    `json:"version"`
		Socket  string `json:"socket"`
	}
	if err := json.Unmarshal(data, &ep); err != nil || ep.Version != daemonProtocolVersion || !filepath.IsAbs(ep.Socket) {
		return ""
	}
	return ep.Socket
}

// PingDaemon checks whether a live CodeEagle daemon is serving on socket.
func PingDaemon(ctx context.Context, socket string) error {
	if socket == "" {
		return errors.New("empty daemon socket path")
	}
	dialCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	conn, err := (&net.Dialer{Timeout: 250 * time.Millisecond}).DialContext(dialCtx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	req := struct {
		Version   int    `json:"version"`
		Operation string `json:"operation"`
	}{Version: daemonProtocolVersion, Operation: "ping"}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return err
	}
	var resp struct {
		Version int    `json:"version"`
		Error   string `json:"error"`
	}
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return err
	}
	if resp.Version != daemonProtocolVersion {
		return fmt.Errorf("unsupported daemon protocol version %d", resp.Version)
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	return nil
}

func replaceEnv(base []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+val)
}

// StartOrReuseDaemon reuses an already-running daemon for the prepared index,
// or starts `codeeagle worker --project project` under the index HOME and waits
// until its Unix socket answers ping.
func StartOrReuseDaemon(ctx context.Context, binary string, p Prepared, logPath string, waitTimeout time.Duration) (*DaemonHandle, error) {
	if waitTimeout <= 0 {
		waitTimeout = daemonStartTimeout
	}
	socket := DaemonSocketPath(p)
	if socket == "" {
		return nil, errors.New("prepared manifest has no index HOME or config path for daemon socket")
	}
	if PingDaemon(ctx, socket) == nil {
		return &DaemonHandle{Socket: socket, Reused: true}, nil
	}
	if alt := discoverDaemonJSONSocket(p.Home); alt != "" && alt != socket && PingDaemon(ctx, alt) == nil {
		return &DaemonHandle{Socket: alt, Reused: true}, nil
	}

	cmd := exec.Command(binary, "worker", "--project", "project")
	cmd.Env = replaceEnv(os.Environ(), "HOME", p.Home)
	dir := filepath.Join(p.Home, "project")
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		cmd.Dir = dir
	} else if p.Home != "" {
		cmd.Dir = p.Home
	}

	var logFile *os.File
	if logPath != "" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			return nil, err
		}
		logFile = f
		cmd.Stdout = f
		cmd.Stderr = f
	}

	if err := cmd.Start(); err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, fmt.Errorf("start codeeagle worker: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	h := &DaemonHandle{
		Socket: socket,
		Reused: false,
		cmd:    cmd,
		done:   done,
		logf:   logFile,
	}

	readLogTail := func() string {
		if logPath == "" {
			return ""
		}
		b, err := os.ReadFile(logPath)
		if err != nil {
			return ""
		}
		s := strings.TrimSpace(string(b))
		if len(s) > 2048 {
			s = s[len(s)-2048:]
		}
		return s
	}

	deadline := time.NewTimer(waitTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(daemonPollInterval)
	defer ticker.Stop()

	for {
		if PingDaemon(ctx, socket) == nil {
			return h, nil
		}
		select {
		case err := <-done:
			if logFile != nil {
				_ = logFile.Close()
			}
			tail := readLogTail()
			if tail != "" {
				return nil, fmt.Errorf("codeeagle worker exited before socket %s was ready (%v): %s", socket, err, tail)
			}
			return nil, fmt.Errorf("codeeagle worker exited before socket %s was ready: %v", socket, err)
		case <-ctx.Done():
			_ = h.Stop()
			return nil, ctx.Err()
		case <-deadline.C:
			_ = h.Stop()
			tail := readLogTail()
			if tail != "" {
				return nil, fmt.Errorf("timed out waiting %s for daemon socket %s: %s", waitTimeout, socket, tail)
			}
			return nil, fmt.Errorf("timed out waiting %s for daemon socket %s", waitTimeout, socket)
		case <-ticker.C:
		}
	}
}

// Stop terminates a daemon started by StartOrReuseDaemon. Reused daemons are
// left running.
func (h *DaemonHandle) Stop() error {
	if h == nil || h.Reused || h.cmd == nil || h.cmd.Process == nil {
		return nil
	}
	var stopErr error
	h.once.Do(func() {
		_ = h.cmd.Process.Signal(syscall.SIGTERM)
		timer := time.NewTimer(daemonStopTimeout)
		defer timer.Stop()
		select {
		case <-h.done:
		case <-timer.C:
			_ = h.cmd.Process.Kill()
			<-h.done
		}
		if h.logf != nil {
			if err := h.logf.Close(); err != nil {
				stopErr = err
			}
		}
	})
	return stopErr
}
