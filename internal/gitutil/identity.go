package gitutil

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Identity separates the checkout to read from the repository it belongs to.
// RepositoryID identifies shared Git history, independent of clone location.
// ViewID deliberately remains machine-local to prevent dirty-layer leakage
// between separate clones sharing the same downloaded main index.
type Identity struct {
	Root, CommonDir, GitDir, RepositoryID, ViewID, Branch string
	RepositoryIDSource                                    string // root-commits, origin-url, or git-common-dir
	LegacyRepositoryID                                    string // old canonical-common-directory hash
}

func identityDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum[:12])
}

// LocalViewID names one checkout, not its portable main-index identity.
func LocalViewID(common, gitDir string) string {
	name := "root"
	if gitDir != common {
		name = filepath.Base(gitDir)
	}
	return name + "-" + identityDigest(gitDir)
}

// normalizedOrigin excludes credentials, transport spelling, default ports,
// trailing slash and .git. Host names are case-insensitive; paths are not.
// A file/local origin is only as portable as that configured path. With no
// origin and no complete ancestry we explicitly retain the legacy path ID.
func normalizedOrigin(origin, root string) string {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return ""
	}
	if !strings.Contains(origin, "://") && !filepath.IsAbs(origin) && !strings.HasPrefix(origin, ".") {
		if host, p, ok := strings.Cut(origin, ":"); ok && !strings.Contains(host, "/") {
			if _, h, ok := strings.Cut(host, "@"); ok {
				host = h
			}
			origin = "ssh://" + host + "/" + p
		}
	}
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	if u.Scheme == "file" || u.Scheme == "" {
		p := u.Path
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		return "file:" + filepath.ToSlash(filepath.Clean(p))
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	port := u.Port()
	defaultPort := (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") || (u.Scheme == "ssh" && port == "22")
	if port != "" && !defaultPort {
		host = net.JoinHostPort(host, port)
	}
	p := strings.TrimSuffix(strings.TrimRight(u.EscapedPath(), "/"), ".git")
	return host + "/" + strings.TrimLeft(p, "/")
}

func portableRepositoryID(ctx context.Context, root, common string) (string, string, error) {
	shallow, err := os.ReadFile(filepath.Join(common, "shallow"))
	if err != nil && !os.IsNotExist(err) {
		return "", "", err
	}
	boundaries := map[string]bool{}
	for _, oid := range strings.Fields(string(shallow)) {
		boundaries[oid] = true
	}
	roots, err := rootCommits(ctx, root, common, shallow)
	if err != nil {
		return "", "", err
	}
	complete := len(roots) > 0
	for _, oid := range roots {
		if boundaries[oid] {
			complete = false
		}
	}
	if complete {
		return identityDigest("git-roots-v1\x00" + strings.Join(roots, "\x00")), "root-commits", nil
	}
	origin, err := identityGit(ctx, root, "config", "--get", "remote.origin.url")
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	if err == nil {
		if key := normalizedOrigin(origin, root); key != "" {
			return identityDigest("git-origin-v1\x00" + key), "origin-url", nil
		}
	}
	return identityDigest(common), "git-common-dir", nil
}

// The root commits reachable from a commit never change, but listing them
// walks the whole history: 0.3 s on a 40k-commit repository, paid by every
// query. They are therefore cached per (common dir, HEAD commit, shallow
// boundary), in memory and in the user cache directory.
var rootCache sync.Map // key -> []string

// persistRootsAfter keeps small repositories (and every test's throwaway
// repository) out of the user cache directory: their walk is already cheap.
var persistRootsAfter = 50 * time.Millisecond

func rootCommits(ctx context.Context, root, common string, shallow []byte) ([]string, error) {
	head, err := identityGit(ctx, root, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil {
		return listRootCommits(ctx, root)
	}
	key := identityDigest("roots-v1\x00" + common + "\x00" + strings.TrimSpace(head) + "\x00" + string(shallow))
	if v, ok := rootCache.Load(key); ok {
		return v.([]string), nil
	}
	file := ""
	if dir, err := os.UserCacheDir(); err == nil {
		file = filepath.Join(dir, "codeeagle", "identity", key)
		if b, err := os.ReadFile(file); err == nil {
			if roots := strings.Fields(string(b)); len(roots) > 0 && validOIDs(roots) {
				rootCache.Store(key, roots)
				return roots, nil
			}
		}
	}
	start := time.Now()
	roots, err := listRootCommits(ctx, root)
	if err != nil {
		return nil, err
	}
	rootCache.Store(key, roots)
	if file != "" && len(roots) > 0 && time.Since(start) >= persistRootsAfter {
		_ = writeFileAtomic(file, []byte(strings.Join(roots, "\n")+"\n"))
	}
	return roots, nil
}

func listRootCommits(ctx context.Context, root string) ([]string, error) {
	out, err := identityGit(ctx, root, "--no-replace-objects", "rev-list", "--max-parents=0", "HEAD")
	if err != nil {
		return nil, err
	}
	roots := strings.Fields(out)
	sort.Strings(roots)
	return roots, nil
}

func validOIDs(oids []string) bool {
	for _, oid := range oids {
		if len(oid) != 40 && len(oid) != 64 {
			return false
		}
		for _, c := range oid {
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".roots-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func canonical(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

// CommonGitDir also works before the first commit, when installing hooks.
func CommonGitDir(path string) (string, error) {
	common, err := runGit(path, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(path, common)
	}
	return canonical(common)
}

func ResolveIdentity(path string) (*Identity, error) {
	return ResolveIdentityContext(context.Background(), path)
}
func identityGit(ctx context.Context, path string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = path
	b, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(b), nil
}
func ResolveIdentityContext(ctx context.Context, path string) (*Identity, error) {
	// One probe avoids four process starts on every worktree query. Older
	// Git versions and paths containing newlines use the individual probes,
	// whose outputs do not need to be split into records.
	batched := map[string]string{}
	if raw, err := identityGit(ctx, path, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir", "--absolute-git-dir", "--abbrev-ref", "HEAD"); err == nil {
		parts := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
		if len(parts) == 4 && filepath.IsAbs(parts[0]) && filepath.IsAbs(parts[1]) && filepath.IsAbs(parts[2]) {
			batched["rev-parse --show-toplevel"] = parts[0]
			batched["rev-parse --git-common-dir"] = parts[1]
			batched["rev-parse --absolute-git-dir"] = parts[2]
			batched["rev-parse --abbrev-ref HEAD"] = parts[3]
		}
	}
	run := func(path string, args ...string) (string, error) {
		if value, ok := batched[strings.Join(args, " ")]; ok {
			return value, nil
		}
		b, e := identityGit(ctx, path, args...)
		return strings.TrimSpace(b), e
	}
	root, err := run(path, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	root, err = canonical(root)
	if err != nil {
		return nil, err
	}
	common, err := run(root, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(root, common)
	}
	common, err = canonical(common)
	if err != nil {
		return nil, err
	}
	gd, err := run(root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	gd, err = canonical(gd)
	if err != nil {
		return nil, err
	}
	branch, err := run(root, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(branch, "@") || strings.ContainsAny(branch, ":\x00") {
		return nil, fmt.Errorf("branch %q uses reserved scope syntax", branch)
	}
	repositoryID, source, err := portableRepositoryID(ctx, root, common)
	if err != nil {
		return nil, err
	}
	view := "root"
	if gd != common {
		view = filepath.Base(gd)
	}
	if strings.ContainsAny(view, ":\x00") {
		return nil, fmt.Errorf("worktree admin name %q cannot be a scope component", view)
	}
	return &Identity{Root: root, CommonDir: common, GitDir: gd, RepositoryID: repositoryID, RepositoryIDSource: source, LegacyRepositoryID: identityDigest(common), ViewID: LocalViewID(common, gd), Branch: branch}, nil
}
func (i *Identity) CommittedScope() string {
	if i.Branch == "HEAD" {
		return "@d/" + i.RepositoryID + "/" + i.ViewID
	}
	return i.Branch
}
func (i *Identity) DirtyScope() string { return "@w/" + i.RepositoryID + "/" + i.ViewID }

// MainWorktreeRoot maps a linked checkout back to the original checkout's
// graph path prefix, including repositories with a separate git directory.
func MainWorktreeRoot(path string) (string, error) {
	out, err := runGitRaw(path, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	for _, field := range strings.Split(out, "\x00") {
		if strings.HasPrefix(field, "worktree ") {
			return canonical(strings.TrimPrefix(field, "worktree "))
		}
	}
	return "", fmt.Errorf("no main worktree found")
}

// ResolveReadBranches is the checked entry point used by database opens.
// This supplies committed scopes. The graph read adapter prepends the
// checkout's published dirty manifest inside the request snapshot.
func ResolveReadBranches(paths []string) (string, []string, error) {
	if len(paths) == 0 {
		return "default", []string{"default", "main"}, nil
	}
	if _, err := runGit(paths[0], "rev-parse", "--show-toplevel"); err != nil {
		return "default", []string{"default", "main"}, nil
	}
	id, err := ResolveIdentity(paths[0])
	if err != nil {
		return "", nil, err
	}
	base := id.CommittedScope()
	reads := []string{base}
	def, _, err := ResolveDefaultBranch(paths[0])
	if err != nil {
		return "", nil, err
	}
	if def != base {
		reads = append(reads, def)
	}
	return base, reads, nil
}

// LiveWorktreeScopes uses NUL records, preserving spaces/newlines in roots.
func LiveWorktreeScopes(path string) (map[string]bool, error) {
	return LiveWorktreeScopesContext(context.Background(), path)
}
func LiveWorktreeScopesContext(ctx context.Context, path string) (map[string]bool, error) {
	common, err := identityGit(ctx, path, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	common = strings.TrimSpace(common)
	if !filepath.IsAbs(common) {
		common = filepath.Join(path, common)
	}
	common, err = canonical(common)
	if err != nil {
		return nil, err
	}
	identity, err := ResolveIdentityContext(ctx, path)
	if err != nil {
		return nil, err
	}
	repositoryID := identity.RepositoryID
	out, err := identityGit(ctx, path, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, record := range strings.Split(out, "\x00\x00") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fields := strings.Split(record, "\x00")
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "worktree ") {
			continue
		}
		root := strings.TrimPrefix(fields[0], "worktree ")
		if _, err := os.Stat(root); os.IsNotExist(err) {
			continue
		}
		gd := filepath.Join(root, ".git")
		info, err := os.Stat(gd)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			data, err := os.ReadFile(gd)
			if err != nil {
				return nil, err
			}
			value, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
			if !ok {
				return nil, fmt.Errorf("invalid gitfile in %s", root)
			}
			gd = value
			if !filepath.IsAbs(gd) {
				gd = filepath.Join(root, gd)
			}
		}
		gd, err = canonical(gd)
		if err != nil {
			return nil, err
		}
		view := LocalViewID(common, gd)
		id := Identity{RepositoryID: repositoryID, ViewID: view, Branch: "HEAD"}
		live[id.DirtyScope()] = true
		for _, field := range fields {
			if branch, ok := strings.CutPrefix(field, "branch refs/heads/"); ok {
				live[branch] = true
			}
			if field == "detached" {
				live[id.CommittedScope()] = true
			}
		}
	}
	return live, nil
}
