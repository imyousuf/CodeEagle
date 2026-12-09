package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/imyousuf/CodeEagle/tools/agenteval/retrieval"
)

// provision only creates absent resources. Existing checkouts and executables
// are never reset or rebuilt. prepare subsequently validates their identities.
func provision(o retrieval.Options, source, binarySource, commit string) error {
	missing := func(path string) (bool, error) {
		_, err := os.Stat(path)
		if os.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	repoMissing, e := missing(o.Repo)
	if e != nil {
		return e
	}
	binaryMissing, e := missing(o.Binary)
	if e != nil {
		return e
	}
	if !repoMissing && !binaryMissing {
		return nil
	}
	if _, e = os.Stat(filepath.Join(o.Out, "manifest.json")); e == nil {
		return errors.New("manifest exists but checkout or binary is missing; refusing to recreate run inputs")
	} else if !os.IsNotExist(e) {
		return e
	}
	if commit == "" {
		return errors.New("creating missing inputs requires --head COMMIT")
	}
	if repoMissing {
		if source == "" {
			return errors.New("missing checkout: supply --source LOCAL_REPOSITORY to create the pinned worktree")
		}
		source, e = filepath.Abs(source)
		if e != nil {
			return e
		}
		git := o
		git.Home = ""
		git.Repo = source
		git.Binary = "git"
		resolved, _, err := retrieval.Command(git, "rev-parse", "--verify", commit+"^{commit}")
		if err != nil {
			return fmt.Errorf("resolve pinned commit: %w: %s", err, resolved)
		}
		resolved = strings.TrimSpace(resolved)
		if len(resolved) != 40 && len(resolved) != 64 {
			return fmt.Errorf("invalid resolved commit %q", resolved)
		}
		if e = os.MkdirAll(filepath.Dir(o.Repo), 0755); e != nil {
			return e
		}
		if text, _, err := retrieval.Command(git, "worktree", "add", "--detach", o.Repo, resolved); err != nil {
			return fmt.Errorf("create pinned worktree: %w: %s", err, text)
		}
	}
	if binaryMissing {
		git := o
		git.Home = ""
		git.Binary = "git"
		actual, _, err := retrieval.Command(git, "rev-parse", "HEAD")
		if err != nil {
			return fmt.Errorf("verify binary checkout: %w: %s", err, actual)
		}
		if !strings.HasPrefix(strings.TrimSpace(actual), commit) {
			return fmt.Errorf("refusing build: checkout HEAD %s differs from %s", strings.TrimSpace(actual), commit)
		}
		if !filepath.IsAbs(o.Binary) {
			return errors.New("missing executable: --binary must give an explicit output path for automatic build")
		}
		if binarySource == "" {
			binarySource = o.Repo
		}
		binarySource, e = filepath.Abs(binarySource)
		if e != nil {
			return e
		}
		if _, e = os.Stat(filepath.Join(binarySource, "cmd", "codeeagle")); e != nil {
			return fmt.Errorf("binary source must contain cmd/codeeagle: %w", e)
		}
		if e = os.MkdirAll(filepath.Dir(o.Binary), 0755); e != nil {
			return e
		}
		file, e := os.CreateTemp(filepath.Dir(o.Binary), ".codeeagle-building-*")
		if e != nil {
			return e
		}
		path := file.Name()
		if e = file.Close(); e != nil {
			return e
		}
		defer os.Remove(path)
		build := buildOptions(o, binarySource)
		if text, _, err := retrieval.Command(build, "build", "-o", path, "./cmd/codeeagle"); err != nil {
			return fmt.Errorf("build codeeagle: %w: %s", err, text)
		}
		if e = os.Rename(path, o.Binary); e != nil {
			return e
		}
	}
	return nil
}

func buildOptions(o retrieval.Options, source string) retrieval.Options {
	o.Binary = "go"
	o.Repo = source
	// HOME isolation applies to indexed CodeEagle commands. The compiler needs
	// the caller's normal GOPATH, GOMODCACHE and GOCACHE defaults.
	o.Home = ""
	return o
}
