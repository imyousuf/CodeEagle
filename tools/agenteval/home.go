package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

const socketSuffix = "project/.CodeEagle/codeeagle.sock"

// Keep below both Linux's 108-byte and BSD's 104-byte sun_path arrays,
// including the terminating NUL. The result files need no such restriction.
const maxSocketPath = 103

func checkHome(home string) error {
	socket := filepath.Join(home, filepath.FromSlash(socketSuffix))
	if len(socket) > maxSocketPath {
		return fmt.Errorf("index HOME produces a %d-byte Unix socket path (maximum %d); use --home with a shorter absolute path", len(socket), maxSocketPath)
	}
	return nil
}

func resolveHome(out, requested string) (string, error) {
	if requested != "" {
		home, err := filepath.Abs(requested)
		if err != nil {
			return "", err
		}
		if err = checkHome(home); err != nil {
			return "", err
		}
		return home, nil
	}
	data, err := os.ReadFile(filepath.Join(out, "manifest.json"))
	if err == nil {
		var m Manifest
		if err = json.Unmarshal(data, &m); err != nil {
			return "", err
		}
		if m.Home == "" || !filepath.IsAbs(m.Home) {
			return "", fmt.Errorf("manifest has no absolute index HOME")
		}
		if err = checkHome(m.Home); err != nil {
			return "", err
		}
		return m.Home, nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	// Avoid nesting under Out: workspace paths often already exceed sun_path's
	// limit. Respect TMPDIR when it is short enough, otherwise use /tmp.
	parent, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", err
	}
	if checkHome(filepath.Join(parent, "ce-eval-1234567890")) != nil {
		parent = "/tmp"
	}
	home, err := os.MkdirTemp(parent, "ce-eval-")
	if err != nil {
		return "", err
	}
	if err = checkHome(home); err != nil {
		return "", err
	}
	return home, nil
}
