package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/transcript"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type layerParseFailure struct{ error }
type layerParser struct {
	parser.Parser
	markTranscripts bool
}

func (p layerParser) ParseFile(path string, content []byte) (*parser.ParseResult, error) {
	return p.ParseFileWithHash(context.Background(), path, content, computeContentHash(content))
}
func (p layerParser) ParseFileWithHash(ctx context.Context, path string, content []byte, hash string) (result *parser.ParseResult, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = layerParseFailure{fmt.Errorf("parser panic: %v", v)}
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if hp, ok := p.Parser.(parser.ContentHashParser); ok {
		result, err = hp.ParseFileWithHash(ctx, path, content, hash)
	} else {
		result, err = p.Parser.ParseFile(path, content)
	}
	if err != nil {
		return nil, layerParseFailure{err}
	}
	if result == nil {
		return nil, layerParseFailure{errors.New("nil parse result")}
	}
	result = parser.NewClassifier().Classify(result)
	format := ""
	if p.markTranscripts && transcript.MayBeTranscript(path) {
		if f := transcript.FormatFor(path, content); f != nil {
			format = f.Name()
		}
	}
	for _, n := range result.Nodes {
		if isFileTypeNode(n.Type) && n.Type != graph.NodeDirectory {
			if n.Properties == nil {
				n.Properties = map[string]string{}
			}
			if n.Properties[graph.PropContentHash] == "" {
				n.Properties[graph.PropContentHash] = hash
			}
			if n.Properties[graph.PropMimeType] == "" {
				n.Properties[graph.PropMimeType] = detectMIMEType(path)
			}
			if format != "" {
				n.Properties[graph.PropIsTranscript] = "true"
				n.Properties[graph.PropTranscriptFormat] = format
			}
		}
	}
	return result, ctx.Err()
}

func (idx *Indexer) syncLayers(ctx context.Context, paths []string, configDir string, full bool) error {
	statePath := filepath.Join(configDir, syncStateFile)
	state, err := LoadSyncState(statePath)
	if err != nil {
		return err
	}
	for _, root := range paths {
		if err := idx.upgradeIdentityState(state); err != nil {
			return err
		}
		if err := idx.syncLayerRepository(ctx, root, state, full); err != nil {
			return err
		}
		if err := state.Save(statePath); err != nil {
			return err
		}
	}
	return nil
}

func (idx *Indexer) syncLayerRepository(ctx context.Context, root string, state *SyncState, full bool) error {
	id, err := gitutil.ResolveIdentity(root)
	if err != nil {
		return err
	}
	if idx.layerBranch != "" {
		if strings.HasPrefix(idx.layerBranch, "@") || strings.ContainsAny(idx.layerBranch, ":\x00") {
			return fmt.Errorf("reserved branch %q", idx.layerBranch)
		}
		id.Branch = idx.layerBranch
	}
	backend := idx.layerStore.LayerStorage()
	manifests := layers.NewStore(backend)
	def, defaultRef, err := gitutil.ResolveDefaultBranch(root)
	if err != nil {
		return err
	}
	// Replay a durable oversized main publication before inspecting inventory.
	// Its inventory is the final journal operation, so recovery never plans a
	// new advance from a partially published repository head.
	if err := idx.layerStore.PhysicalView(def, []string{def}).ResumeMain(ctx); err != nil {
		return err
	}
	prefix := strings.TrimSuffix(filepath.ToSlash(idx.toRelativePath(filepath.Join(root, "__layer_path__"))), "__layer_path__")
	prefix = strings.TrimSuffix(prefix, "/")
	configHash := idx.layerConfigHash
	if configHash == "" {
		configHash, _ = parsecache.HashConfig(struct{ Transcripts bool }{idx.markTranscripts})
	}
	// Manifest freshness includes parser identities, while each file's cache
	// key retains the language-independent config hash. An identity upgrade
	// inventories main again but only misses blobs for the changed language.
	manifestConfigHash, _ := parsecache.HashConfig(struct {
		Config   string
		Versions map[parser.Language]string
	}{configHash, parser.ClassifiedVersions()})
	b := layers.Builder{Cache: backend.Cache(), RepositoryID: id.RepositoryID, PathPrefix: prefix, Select: func(path string) (parser.Parser, string, string) {
		rel := strings.TrimPrefix(path, prefix+"/")
		if prefix == "" {
			rel = path
		}
		if idx.matcher.MatchFile(filepath.Join(root, rel)) {
			return nil, "", ""
		}
		p, ok := idx.registry.ParserForFile(path)
		if !ok {
			return nil, "", ""
		}
		return layerParser{p, idx.markTranscripts}, parser.ClassifiedVersion(p.Language()), configHash
	}}
	failed := map[string]bool{}
	preserve := func(prior map[string]layers.File) func(string, error) (layers.File, bool) {
		return func(path string, e error) (layers.File, bool) {
			var parseErr layerParseFailure
			if !errors.As(e, &parseErr) {
				return layers.File{}, false
			}
			failed[path] = true
			rel := path
			if prefix != "" {
				rel = strings.TrimPrefix(path, prefix+"/")
			}
			idx.warnFileFailure(filepath.Join(root, rel), e)
			if f, ok := prior[path]; ok {
				return f, true
			}
			return layers.File{Deleted: true}, true
		}
	}
	mainState, err := manifests.MainState(ctx, id.RepositoryID)
	if err != nil {
		return err
	}
	if mainState.HeadCommit != "" {
		states, err := manifests.Repositories(ctx)
		if err != nil {
			return err
		}
		var inventory map[string]layers.File
		for _, state := range states {
			if state.RepositoryID != id.RepositoryID || state.BaseCommit == mainState.HeadCommit || (state.ParentScope != "" && state.ParentScope != def) {
				continue
			}
			if inventory == nil {
				inventory, err = manifests.MainFiles(ctx, id.RepositoryID, nil)
				if err != nil {
					return err
				}
			}
			if err := manifests.FinishAdvance(ctx, state.Scope, id.RepositoryID, mainState.HeadCommit, inventory); err != nil {
				return err
			}
		}
	}
	// Bootstrap main from its ref even when the first caller is a feature worktree.
	// A feature sync never advances an already materialized main.
	prefixChanged := mainState.HeadCommit != "" && mainState.PathPrefix != prefix
	if mainState.HeadCommit == "" || id.CommittedScope() == def || prefixChanged || mainState.ConfigHash != manifestConfigHash {
		b.Failed = func(path string, e error) (layers.File, bool) {
			prior, loadErr := manifests.MainFiles(ctx, id.RepositoryID, []string{path})
			if loadErr != nil {
				return layers.File{}, false
			}
			return preserve(prior)(path, e)
		}
		var changes layers.Manifest
		// Files that failed to parse before are retried by themselves: a file
		// that keeps failing (a Helm template, say) must not turn every
		// later sync into a full inventory and publication of main.
		var retry []string
		retryOK := mainState.RetryPaths == "" || json.Unmarshal([]byte(mainState.RetryPaths), &retry) == nil
		if mainState.HeadCommit == "" || full || prefixChanged || mainState.ConfigHash != manifestConfigHash || !retryOK {
			old, loadErr := manifests.MainFiles(ctx, id.RepositoryID, nil)
			if loadErr != nil {
				return loadErr
			}
			changes, err = b.Main(ctx, root, def, defaultRef)
			if err == nil {
				for path := range old {
					if _, ok := changes.Files[path]; !ok {
						changes.Files[path] = layers.File{Deleted: true}
					}
				}
			}
		} else {
			changes, err = b.Committed(ctx, root, def, mainState.HeadCommit, defaultRef)
			if err == nil && len(retry) > 0 {
				var again layers.Manifest
				if again, err = b.Paths(ctx, root, def, defaultRef, retry); err == nil {
					for path, f := range again.Files {
						if _, changed := changes.Files[path]; !changed {
							changes.Files[path] = f
						}
					}
				}
			}
		}
		if err != nil {
			return fmt.Errorf("build main layer from %s: %w", defaultRef, err)
		}
		for path := range failed {
			delete(changes.Files, path)
		}
		changes.ConfigHash = manifestConfigHash
		changes.PathPrefix = prefix
		changes.PreviousPrefix = mainState.PreviousPrefix
		changes.PrefixChanged = mainState.PrefixChanged
		if prefixChanged {
			changes.PreviousPrefix = mainState.PathPrefix
			changes.PrefixChanged = true
		}
		changes.RetryPaths = layerRetries(failed)
		if len(changes.Files) > 0 || prefixChanged || changes.ConfigHash != mainState.ConfigHash || changes.HeadCommit != mainState.HeadCommit || changes.RetryPaths != mainState.RetryPaths {
			if err := publishMainAdvance(ctx, idx.layerStore, changes, idx.beforeMainFile, idx.beforeMainPublish); err != nil {
				return err
			}
			idx.recordLayerChanges(changes)
		}
		mainState, err = manifests.MainState(ctx, id.RepositoryID)
		if err != nil {
			return err
		}
		bs := state.GetBranchState(def)
		bs.LastCommit = changes.HeadCommit
		bs.RetryPaths = repositoryRetryPaths(idx, root)
	}
	head, err := gitutil.GetCurrentHEAD(root)
	if err != nil {
		return err
	}
	scopes := []string{id.DirtyScope()}
	if idx.layerBranch != "" {
		head = idx.layerBranch
		if idx.layerBranch == def {
			head = mainState.HeadCommit
		}
		scopes = nil
	}
	if id.CommittedScope() != def {
		scopes = append([]string{id.CommittedScope()}, scopes...)
	}
	for _, scope := range scopes {
		failed = map[string]bool{}
		prior, err := manifests.LoadRepository(ctx, scope, id.RepositoryID)
		if err != nil {
			return err
		}
		b.Failed = preserve(prior.Files)
		var m layers.Manifest
		if scope == id.DirtyScope() {
			m, err = b.Dirty(ctx, root, scope, head)
			m.ParentScope = id.CommittedScope()
		} else {
			m, err = b.Committed(ctx, root, scope, mainState.HeadCommit, head)
			head = m.HeadCommit
		}
		if err != nil {
			return err
		}
		m.ConfigHash = manifestConfigHash
		m.PathPrefix = prefix
		m.RetryPaths = layerRetries(failed)
		if _, err := manifests.ReplaceRepository(ctx, m, prior.Generation); err != nil {
			return err
		}
		if err := idx.layerStore.RetireMaterializedLayer(ctx, scope); err != nil {
			return err
		}
		idx.recordLayerChanges(m)
	}
	bs := state.GetBranchState(id.CommittedScope())
	bs.LastCommit = head
	bs.RepositoryID = id.RepositoryID
	bs.Timestamp = time.Now()
	bs.RetryPaths = repositoryRetryPaths(idx, root)
	return nil
}

func layerRetries(failed map[string]bool) string {
	if len(failed) == 0 {
		return ""
	}
	paths := make([]string, 0, len(failed))
	for path := range failed {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	b, _ := json.Marshal(paths)
	return string(b)
}

func (idx *Indexer) recordLayerChanges(m layers.Manifest) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.changedFiles == nil {
		idx.changedFiles = map[string]struct{}{}
	}
	for path, f := range m.Files {
		idx.changedFiles[path] = struct{}{}
		if !f.Deleted {
			idx.filesIndexed++
		}
	}
	idx.lastIndex = time.Now()
}
