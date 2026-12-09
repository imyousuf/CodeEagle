package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultHomeSupportsLongWorkspaceAndReusesManifest(t *testing.T) {
	out := filepath.Join(t.TempDir(), strings.Repeat("workspace-", 18), "eval", "runs", "run")
	// A long TMPDIR must not reintroduce the same bug through MkdirTemp.
	t.Setenv("TMPDIR", filepath.Join(out, "tmp"))
	home, err := resolveHome(out, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	socket := filepath.Join(home, filepath.FromSlash(socketSuffix))
	if len(socket) > maxSocketPath {
		t.Fatalf("socket path length %d: %s", len(socket), socket)
	}
	if err = os.MkdirAll(filepath.Dir(socket), 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("default HOME cannot bind worker socket: %v", err)
	}
	listener.Close()
	if err = os.MkdirAll(out, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(Manifest{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(out, "manifest.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	again, err := resolveHome(out, "")
	if err != nil || again != home {
		t.Fatalf("manifest HOME changed: %s -> %s (%v)", home, again, err)
	}
}

func TestExplicitLongHomeFailsWithActionableError(t *testing.T) {
	_, err := resolveHome(t.TempDir(), filepath.Join(t.TempDir(), strings.Repeat("x", 120)))
	if err == nil || !strings.Contains(err.Error(), "use --home") {
		t.Fatalf("expected socket length guidance: %v", err)
	}
}
