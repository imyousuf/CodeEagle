package cli

import (
	"archive/tar"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/snapshot"
	"github.com/imyousuf/CodeEagle/internal/snapshot/remote"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/spf13/cobra"
)

func newIndexCmd() *cobra.Command {
	root := &cobra.Command{Use: "index", Short: "Publish or download a portable main-branch index"}
	var to, from, commit string
	var keep int
	var force bool
	export := &cobra.Command{Use: "export --to URL", Args: cobra.NoArgs, Short: "Stream a main-only snapshot to gs://, s3:// or file://", RunE: func(c *cobra.Command, _ []string) error {
		if to == "" {
			return fmt.Errorf("--to is required")
		}
		cfg, e := commandConfig(c.Context())
		if e != nil {
			return e
		}
		m, e := exportIndex(c.Context(), cfg, to, keep)
		if e != nil {
			return e
		}
		return json.NewEncoder(c.OutOrStdout()).Encode(m)
	}}
	export.Flags().StringVar(&to, "to", "", "snapshot store URL")
	export.Flags().IntVar(&keep, "keep", 3, "number of snapshots to retain")
	root.AddCommand(routeCommand(export, "index", "export"))
	pull := &cobra.Command{Use: "pull --from URL", Args: cobra.NoArgs, Short: "Verify, install and incrementally sync a portable index", RunE: func(c *cobra.Command, _ []string) error {
		if from == "" {
			return fmt.Errorf("--from is required")
		}
		cfg, e := commandConfig(c.Context())
		if e != nil {
			return e
		}
		m, e := pullIndex(c.Context(), cfg, from, commit, force, func(ctx context.Context, cfg *config.Config) error {
			log := func(f string, a ...any) { fmt.Fprintf(c.ErrOrStderr(), f+"\n", a...) }
			if e := RunSync(ctx, cfg, repoPaths(cfg), false, false, log, log); e != nil {
				return e
			}
			return reconcilePulledVectors(ctx, cfg, defaultIndexBranch(cfg), log)
		})
		if e != nil {
			return e
		}
		for _, warning := range m.Warnings {
			fmt.Fprintln(c.ErrOrStderr(), warning)
		}
		return json.NewEncoder(c.OutOrStdout()).Encode(m)
	}}
	pull.Flags().StringVar(&from, "from", "", "snapshot store URL")
	pull.Flags().StringVar(&commit, "commit", "", "select an exact snapshot commit (unique abbreviation accepted)")
	pull.Flags().BoolVar(&force, "force", false, "replace this project's existing index")
	root.AddCommand(pull)
	return root
}

func indexRepository(cfg *config.Config) (*gitutil.Identity, error) {
	paths := repoPaths(cfg)
	if len(paths) != 1 {
		return nil, fmt.Errorf("index export/pull requires exactly one configured Git repository")
	}
	return gitutil.ResolveIdentity(paths[0])
}

func exportIndex(ctx context.Context, cfg *config.Config, to string, keep int) (snapshot.Manifest, error) {
	id, e := indexRepository(cfg)
	if e != nil {
		return snapshot.Manifest{}, e
	}
	remoteStore, e := remote.Open(ctx, to)
	if e != nil {
		return snapshot.Manifest{}, e
	}
	defer remoteStore.Close()
	var s *embedded.BranchStore
	var vs *vectorstore.VectorStore
	if o, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
		s = o.graph
		vs = o.vectors
	} else {
		if ctx.Value(directLeaseKey{}) == nil {
			lease, e := daemon.ReadLock(ctx, cfg.ResolveDBPath(dbPath))
			if e != nil {
				return snapshot.Manifest{}, e
			}
			defer lease.Close()
		}
		s, _, e = embedded.OpenReadOnly(cfg, repoPaths(cfg), dbPath)
		if e != nil {
			return snapshot.Manifest{}, e
		}
		defer s.Close()
	}
	seed := snapshot.Manifest{RepositoryID: id.RepositoryID, IdentitySource: id.RepositoryIDSource, CodeEagleVersion: Version, ParserVersions: parser.ClassifiedVersions(), Sizes: map[string]int64{}}
	return snapshot.Export(ctx, remoteStore, seed, keep, func(ctx context.Context, tw *tar.Writer) (snapshot.Manifest, error) {
		m := seed
		e := s.Snapshot(ctx, func(ctx context.Context) error {
			state, e := layers.NewStore(s.LayerStorage()).MainState(ctx, id.RepositoryID)
			if e != nil {
				return e
			}
			if state.HeadCommit == "" {
				return fmt.Errorf("main inventory missing; run sync before export")
			}
			def, _, e := gitutil.ResolveDefaultBranch(id.Root)
			if e != nil {
				return e
			}
			if state.Scope != def {
				return fmt.Errorf("inventory is not the default branch")
			}
			m.Commit = state.HeadCommit
			m.Branch = state.Scope
			ids := map[string]bool{}
			nodePrefix := "n:" + state.Scope + ":"
			emit := func(family string) func([]byte, []byte) error {
				return func(k, v []byte) error {
					if family == "graph" {
						if id, ok := strings.CutPrefix(string(k), nodePrefix); ok {
							ids[id] = true
						}
					}
					m.Sizes[family] += int64(len(k) + len(v))
					return snapshot.WriteEntry(tw, family+"/"+hex.EncodeToString(k), v)
				}
			}
			if _, e = s.BackupMain(ctx, id.RepositoryID, emit("graph")); e != nil {
				return e
			}
			index := func(r io.Reader, n int64) error {
				m.Sizes["vec.idx"] = n
				if e := tw.WriteHeader(&tar.Header{Name: "vec.idx", Size: n, Mode: 0600, Typeflag: tar.TypeReg}); e != nil {
					return e
				}
				_, e := io.CopyN(tw, r, n)
				return e
			}
			if vs != nil {
				backgroundVectorLane.Lock()
				defer backgroundVectorLane.Unlock()
				meta, e := vs.LoadMetaOnly()
				if e != nil {
					return e
				}
				if meta != nil {
					m.Embedding = snapshot.Embedding{Provider: meta.Provider, Model: meta.Model, Dimensions: meta.Dimensions}
				}
				return vs.SnapshotMain(ctx, state.Scope, ids, emit("vectors"), index)
			}
			if _, e = os.Stat(filepath.Join(cfg.ConfigDir, "vec.db")); errors.Is(e, os.ErrNotExist) {
				return nil
			} else if e != nil {
				return e
			}
			p, e := vectorstore.OpenBadger(filepath.Join(cfg.ConfigDir, "vec.db"), filepath.Join(cfg.ConfigDir, "vec.idx"), true)
			if e != nil {
				return e
			}
			defer p.Close()
			meta, e := p.LoadMeta(state.Scope)
			if e != nil {
				return e
			}
			if meta != nil {
				m.Embedding = snapshot.Embedding{Provider: meta.Provider, Model: meta.Model, Dimensions: meta.Dimensions}
			}
			return p.SnapshotMain(ctx, state.Scope, ids, emit("vectors"), index)
		})
		return m, e
	})
}

func pullIndex(ctx context.Context, cfg *config.Config, from, commit string, force bool, sync func(context.Context, *config.Config) error) (snapshot.Manifest, error) {
	id, e := indexRepository(cfg)
	if e != nil {
		return snapshot.Manifest{}, e
	}
	target := cfg.ResolveDBPath(dbPath)
	if target == "" || cfg.ConfigDir == "" {
		return snapshot.Manifest{}, fmt.Errorf("initialize a local project with codeeagle init first")
	}
	lease, e := daemon.TryLock(target)
	if e != nil {
		return snapshot.Manifest{}, fmt.Errorf("pull requires an idle database; stop its worker first: %w", e)
	}
	defer lease.Close()
	target = lease.Path
	entries, e := os.ReadDir(target)
	if e != nil {
		return snapshot.Manifest{}, e
	}
	if !force {
		for _, entry := range entries {
			if entry.Name() != "daemon.lock" {
				return snapshot.Manifest{}, fmt.Errorf("index exists; use --force to replace it")
			}
		}
		for _, name := range []string{"vec.db", "vec.idx"} {
			if _, e := os.Stat(filepath.Join(cfg.ConfigDir, name)); e == nil {
				return snapshot.Manifest{}, fmt.Errorf("vector index exists; use --force to replace it")
			} else if !errors.Is(e, os.ErrNotExist) {
				return snapshot.Manifest{}, e
			}
		}
	}
	store, e := remote.Open(ctx, from)
	if e != nil {
		return snapshot.Manifest{}, e
	}
	defer store.Close()
	ancestor := func(commit string) bool {
		cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", commit, "HEAD")
		cmd.Dir = id.Root
		return cmd.Run() == nil
	}
	m, e := snapshot.Choose(ctx, store, id.RepositoryID, commit, ancestor)
	if e != nil {
		return snapshot.Manifest{}, e
	}
	if m.Sizes == nil {
		m.Sizes = map[string]int64{}
	}
	for lang, version := range parser.ClassifiedVersions() {
		if saved, ok := m.ParserVersions[lang]; !ok || saved != version {
			m.Warnings = append(m.Warnings, fmt.Sprintf("Parser %s differs from the snapshot; incremental sync will refresh affected files.", lang))
		}
	}
	keepVectors := false
	if m.Embedding.Model != "" {
		p, e := embedding.DetectProvider(cfg)
		if e == nil && p != nil {
			keepVectors = p.Name() == m.Embedding.Provider && p.ModelName() == m.Embedding.Model && p.Dimensions() == m.Embedding.Dimensions
		}
	}
	if e = os.MkdirAll(filepath.Dir(target), 0700); e != nil {
		return snapshot.Manifest{}, e
	}
	stage, e := os.MkdirTemp(filepath.Dir(target), ".index-pull-*")
	if e != nil {
		return snapshot.Manifest{}, e
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			os.RemoveAll(stage)
		}
	}()
	graphDB, e := embedded.NewBranchStore(filepath.Join(stage, "graph.db"), m.Branch, []string{m.Branch})
	if e != nil {
		return snapshot.Manifest{}, e
	}
	vecDB, e := vectorstore.OpenBadger(filepath.Join(stage, "vec.db"), filepath.Join(stage, "vec.idx"), false)
	if e != nil {
		graphDB.Close()
		return snapshot.Manifest{}, e
	}
	e = snapshot.Download(ctx, store, m, func(tr *tar.Reader) error {
		return graphDB.RestoreMainRecords(ctx, func(setGraph func([]byte, []byte) error) error {
			return vecDB.Restore(ctx, func(setVec func([]byte, []byte) error) error {
				for {
					h, e := tr.Next()
					if e == io.EOF {
						return nil
					}
					if e != nil {
						return e
					}
					if h.Typeflag != tar.TypeReg || h.Size < 0 {
						return fmt.Errorf("invalid snapshot entry")
					}
					if h.Name == "vec.idx" {
						if !keepVectors {
							continue
						}
						w, e := vecDB.CreateIndex()
						if e != nil {
							return e
						}
						_, copyErr := io.CopyN(w, tr, h.Size)
						closeErr := w.Close()
						if copyErr != nil {
							return copyErr
						}
						if closeErr != nil {
							return closeErr
						}
						continue
					}
					family, keyHex, ok := strings.Cut(h.Name, "/")
					if !ok || (family != "graph" && family != "vectors") {
						return fmt.Errorf("unexpected snapshot entry %q", h.Name)
					}
					if family == "vectors" && !keepVectors {
						continue
					}
					k, e := hex.DecodeString(keyHex)
					if e != nil || len(k) == 0 || len(k) > 65535 || h.Size > 128<<20 {
						return fmt.Errorf("invalid snapshot record")
					}
					v, e := io.ReadAll(tr)
					if e != nil {
						return e
					}
					if family == "graph" {
						if !embedded.MainBackupKey(k, m.RepositoryID, m.Branch) {
							return fmt.Errorf("snapshot contains a non-main graph key")
						}
						e = setGraph(k, v)
					} else {
						e = setVec(k, v)
					}
					if e != nil {
						return e
					}
				}
			})
		})
	})
	ge := graphDB.Close()
	ve := vecDB.Close()
	if e != nil {
		return snapshot.Manifest{}, e
	}
	if ge != nil {
		return snapshot.Manifest{}, ge
	}
	if ve != nil {
		return snapshot.Manifest{}, ve
	}
	if !keepVectors {
		os.RemoveAll(filepath.Join(stage, "vec.db"))
		if m.Embedding.Model != "" {
			m.Warnings = append(m.Warnings, "Snapshot vectors refused: the local embedding provider/model/dimensions differ or are unavailable. The graph is retained; sync uses the local model.")
		}
	}
	copy := *cfg
	copy.Graph.DBPath = target
	if e = os.MkdirAll(cfg.ConfigDir, 0700); e != nil {
		return snapshot.Manifest{}, e
	}
	configStage := filepath.Join(stage, "config.yaml")
	if e = config.WriteConfig(&copy, configStage); e != nil {
		return snapshot.Manifest{}, e
	}
	// Keep daemon.lock's inode in place throughout installation. Moving the DB
	// directory would let another process acquire a different lock mid-install.
	graphNames := map[string]bool{}
	for _, entry := range entries {
		if entry.Name() != "daemon.lock" {
			graphNames[entry.Name()] = true
		}
	}
	newEntries, e := os.ReadDir(filepath.Join(stage, "graph.db"))
	if e != nil {
		return snapshot.Manifest{}, e
	}
	for _, entry := range newEntries {
		if entry.Name() != "daemon.lock" {
			graphNames[entry.Name()] = true
		}
	}
	var moves [][2]string
	for name := range graphNames {
		moves = append(moves, [2]string{filepath.Join(stage, "graph.db", name), filepath.Join(target, name)})
	}
	moves = append(moves, [][2]string{{filepath.Join(stage, "vec.db"), filepath.Join(cfg.ConfigDir, "vec.db")}, {filepath.Join(stage, "vec.idx"), filepath.Join(cfg.ConfigDir, "vec.idx")}, {configStage, filepath.Join(cfg.ConfigDir, config.ProjectConfigFile)}}...)
	if e = installIndexFiles(stage, moves); e != nil {
		cleanupStage = false
		return snapshot.Manifest{}, fmt.Errorf("install failed; recovery files retained at %s: %w", stage, e)
	}
	syncCtx := context.WithValue(ctx, directLeaseKey{}, true)
	if e = sync(syncCtx, &copy); e != nil {
		return m, fmt.Errorf("snapshot installed, incremental sync failed (run codeeagle sync to retry): %w", e)
	}
	return m, nil
}

// Roll back every replaced path if installation fails. Old files stay in the
// same-filesystem staging directory until all replacements have succeeded.
func installIndexFiles(stage string, moves [][2]string) error {
	type moved struct {
		src, dst, backup string
		installed, old   bool
	}
	var done []moved
	rollback := func() error {
		var errs []error
		for i := len(done) - 1; i >= 0; i-- {
			m := done[i]
			if m.installed {
				errs = append(errs, os.Rename(m.dst, m.src))
			}
			if m.old {
				errs = append(errs, os.Rename(m.backup, m.dst))
			}
		}
		return errors.Join(errs...)
	}
	for i, p := range moves {
		m := moved{src: p[0], dst: p[1], backup: filepath.Join(stage, fmt.Sprintf("prior-%d", i))}
		if _, e := os.Stat(m.dst); e == nil {
			if e = os.Rename(m.dst, m.backup); e != nil {
				return errors.Join(e, rollback())
			}
			m.old = true
		} else if !errors.Is(e, os.ErrNotExist) {
			return errors.Join(e, rollback())
		}
		done = append(done, m)
		if _, e := os.Stat(m.src); e == nil {
			if e = os.Rename(m.src, m.dst); e != nil {
				return errors.Join(e, rollback())
			}
			done[len(done)-1].installed = true
		} else if !errors.Is(e, os.ErrNotExist) {
			return errors.Join(e, rollback())
		}
	}
	return nil
}

func defaultIndexBranch(cfg *config.Config) string {
	paths := repoPaths(cfg)
	if len(paths) == 0 {
		return "main"
	}
	def, _, e := gitutil.ResolveDefaultBranch(paths[0])
	if e != nil {
		return "main"
	}
	return def
}

func reconcilePulledVectors(ctx context.Context, cfg *config.Config, branch string, log func(string, ...any)) error {
	p, e := embedding.DetectProvider(cfg)
	if e != nil || p == nil {
		return nil
	}
	s, _, e := embedded.OpenReadOnly(cfg, repoPaths(cfg), "")
	if e != nil {
		return e
	}
	defer s.Close()
	v, e := vectorstore.New(s.PhysicalView(branch, []string{branch}), p, branch, filepath.Join(cfg.ConfigDir, "vec.idx"), filepath.Join(cfg.ConfigDir, "vec.db"))
	if e != nil {
		return e
	}
	defer v.Close()
	if _, e = v.Load(); e != nil {
		return e
	}
	if v.NeedsReindex() {
		if e = v.Rebuild(ctx); e != nil {
			return e
		}
	} else {
		if _, _, e = v.Reconcile(ctx, 0); e != nil {
			return e
		}
	}
	log("Reconciled downloaded vectors")
	return v.Save()
}
