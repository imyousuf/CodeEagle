package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/daemon/summaries"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/queue"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/llm"
	"github.com/spf13/cobra"
)

func defaultModelScope(paths []string, scope string) bool {
	current, reads := gitutil.BuildReadBranches(paths)
	return scope == current && current != "HEAD" && !strings.HasPrefix(current, "@") && (current == "default" || len(reads) == 1)
}

// Enrich selected results only after ranking. Package summary text and freshness
// flags never enter vector/keyword scoring. Reads use the request's snapshot.
func stampPackageResults(ctx context.Context, s *embedded.BranchStore, raw json.RawMessage, method, main string, approximate bool) (json.RawMessage, map[string]uint64) {
	counts := map[string]uint64{}
	selected := method == "query" || method == "rag" || method == "find"
	decode := func(b []byte) (any, error) {
		var value any
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		err := d.Decode(&value)
		return value, err
	}
	value, err := decode(raw)
	if err != nil {
		return raw, counts
	}
	cache := map[string]*graph.Node{}
	lookup := func(path, pkg, language string) *graph.Node {
		key := path + "\x00" + pkg + "\x00" + language
		if n, ok := cache[key]; ok {
			return n
		}
		cache[key] = nil
		source := s
		if approximate {
			source = s.View(main, []string{main})
		}
		var owners []*graph.Node
		for _, typ := range []graph.NodeType{graph.NodePackage, graph.NodeModule} {
			ns, e := source.QueryNodes(ctx, graph.NodeFilter{FilePath: path, Type: typ})
			if e == nil {
				owners = append(owners, ns...)
			}
		}
		if language == "typescript" || language == "javascript" {
			if n, e := source.GetNode(ctx, graph.NewNodeID(string(graph.NodePackage), filepath.Dir(path), language)); e == nil {
				owners = append(owners, n)
			}
		}
		if approximate && pkg != "" {
			// A branch may add a file to an existing main package. Package
			// lookup uses idx:pkg; an exact file lookup alone cannot find its owner.
			if ns, e := source.QueryNodes(ctx, graph.NodeFilter{Package: pkg, Language: language}); e == nil {
				for _, n := range ns {
					if summaries.IsPackage(n) && filepath.Dir(n.FilePath) == filepath.Dir(path) {
						owners = append(owners, n)
					}
				}
			}
		}
		for _, n := range owners {
			if pkg != "" && n.Package != pkg {
				continue
			}
			if owner := n.Properties["summary_owner"]; owner != "" {
				n, _ = source.GetNode(ctx, owner)
			}
			if n != nil && n.Properties["package_card"] != "" {
				cache[key] = n
				return n
			}
		}
		if approximate {
			cache[key] = layerPackageCard(ctx, s, path, pkg, language)
			return cache[key]
		}
		return nil
	}
	var walk func(any) bool
	walk = func(value any) bool {
		changed := false
		switch v := value.(type) {
		case map[string]any:
			// Whole-command responses contain the CLI output as a string. Preserve its
			// bytes when no summary metadata is added (including pinned fixtures).
			if out, ok := v["Out"].(string); ok {
				if inner, e := decode([]byte(out)); e == nil {
					if walk(inner) {
						b, _ := json.MarshalIndent(inner, "", "  ")
						v["Out"] = string(b) + "\n"
						changed = true
					}
				}
			}
			if id, ok := v["id"].(string); ok && id != "" {
				pkg, _ := v["package"].(string)
				path, _ := v["file_path"].(string)
				language, _ := v["language"].(string)
				if selected && pkg != "" {
					counts[pkg]++
				}
				props, _ := v["properties"].(map[string]any)
				if selected && path != "" {
					if parent := lookup(path, pkg, language); parent != nil {
						if pkg == "" && parent.Package != "" {
							counts[parent.Package]++
						}
						if parent.Properties["summary_text"] == "" {
							if parent.Properties["layer_card"] == "true" {
								if props == nil {
									props = map[string]any{}
									v["properties"] = props
								}
								props["package_card"] = parent.Properties["package_card"]
								changed = true
							}
							break
						}
						if props == nil {
							props = map[string]any{}
							v["properties"] = props
						}
						for _, key := range []string{"summary_text", "summary_version", "summary_surface_digest", "summary_body_digest", "prompt_version", "model", "generated_at", "stale", "stale_since", "surface_delta"} {
							if text := parent.Properties[key]; text != "" {
								props[key] = text
								changed = true
							}
						}
					}
				}
				if approximate && props != nil {
					if _, ok := props["summary_text"]; ok {
						props["approximate"] = "true"
						changed = true
					}
				}
			}
			for _, child := range v {
				if walk(child) {
					changed = true
				}
			}
		case []any:
			for _, child := range v {
				if walk(child) {
					changed = true
				}
			}
		}
		return changed
	}
	if !walk(value) {
		return raw, counts
	}
	b, e := json.Marshal(value)
	if e != nil {
		return raw, counts
	}
	return b, counts
}

func savedPackages(ctx context.Context, s graph.Store) (map[string]*graph.Node, error) {
	nodes, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodePackage})
	if err != nil {
		return nil, err
	}
	modules, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeModule})
	if err != nil {
		return nil, err
	}
	nodes = append(nodes, modules...)
	out := map[string]*graph.Node{}
	for _, n := range nodes {
		out[n.ID] = n
	}
	return out, nil
}

type packageStore interface {
	graph.Store
	WriteBranch() string
}
type summaryPrimaryKey struct{}

func primaryPackageScope(ctx context.Context, roots []string, scope string) bool {
	if primary, ok := ctx.Value(summaryPrimaryKey{}).(bool); ok {
		return primary
	}
	return defaultModelScope(roots, scope)
}

// Incremental publication uses only file/package point indexes. The old map
// was captured before ReplaceFile; it includes deleted owners and doc siblings.
func publishPackageCards(ctx context.Context, cfg *config.Config, s packageStore, roots []string, old map[string]*graph.Node, force bool, only string, changed ...[]string) error {
	ctx, closeReads := cardBlobContext(ctx)
	defer closeReads()
	if snapshotter, ok := s.(interface {
		Snapshot(context.Context, func(context.Context) error) error
	}); ok {
		return snapshotter.Snapshot(ctx, func(snapshot context.Context) error {
			return buildPackageCards(snapshot, cfg, s, roots, old, force, only, changed...)
		})
	}
	return buildPackageCards(ctx, cfg, s, roots, old, force, only, changed...)
}
func buildPackageCards(ctx context.Context, cfg *config.Config, s packageStore, roots []string, old map[string]*graph.Node, force bool, only string, changed ...[]string) error {
	primary := primaryPackageScope(ctx, roots, s.WriteBranch())
	scoped := len(changed) > 0
	affected := map[string]bool{}
	if scoped {
		for _, path := range changed[0] {
			affected[filepath.Dir(path)] = true
		}
	}
	for _, n := range old {
		affected[filepath.Dir(n.FilePath)] = true
	}
	enabled := primary && (cfg.Agents.AutoSummarize || force || only != "")
	var qs *queue.Store
	defer func() {
		if qs != nil {
			qs.Close()
		}
	}()
	policyChanged := false
	policy := indexer.SummaryPromptVersion + "\x00" + modelKey(cfg)
	if enabled {
		var err error
		qs, err = queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
		if err != nil {
			return err
		}
		previous, e := qs.SummaryPolicy(s.WriteBranch())
		if e != nil {
			return e
		}
		policyChanged = previous != policy
	}
	if scoped && len(affected) == 0 && !policyChanged {
		return nil
	}
	fileCache := map[string][]*graph.Node{}
	byFile := func(path string) ([]*graph.Node, error) {
		if nodes, ok := fileCache[path]; ok {
			return nodes, nil
		}
		nodes, e := s.QueryNodes(ctx, graph.NodeFilter{FilePath: path})
		if e == nil {
			fileCache[path] = nodes
		}
		return nodes, e
	}
	packageMap := map[string]*graph.Node{}
	remember := func(nodes []*graph.Node) {
		for _, n := range nodes {
			if summaries.IsPackage(n) && n.Properties[graph.PropGraphSource] == s.WriteBranch() {
				packageMap[n.ID] = n
			}
		}
	}
	var candidates []*graph.Node
	if !scoped || policyChanged {
		saved, e := savedPackages(ctx, s)
		if e != nil {
			return e
		}
		for _, n := range saved {
			remember([]*graph.Node{n})
		}
		if !scoped {
			var e error
			candidates, e = s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFile})
			if e != nil {
				return e
			}
		}
	}
	if scoped {
		paths := map[string]bool{}
		for _, path := range changed[0] {
			paths[path] = true
			if strings.HasPrefix(strings.ToLower(filepath.Base(path)), "readme") || filepath.Ext(path) == ".md" || filepath.Ext(path) == ".txt" {
				for _, p := range summaries.Files(roots, filepath.Dir(path)) {
					paths[p] = true
				}
			}
		}
		for _, n := range old {
			paths[n.FilePath] = true
		}
		for path := range paths {
			nodes, e := byFile(path)
			if e != nil {
				return e
			}
			remember(nodes)
			candidates = append(candidates, nodes...)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].FilePath < candidates[j].FilePath })
	for _, n := range candidates {
		if n.Type != graph.NodeFile || n.Properties[graph.PropGraphSource] != s.WriteBranch() || (n.Language != "typescript" && n.Language != "javascript") {
			continue
		}
		id := graph.NewNodeID(string(graph.NodePackage), filepath.Dir(n.FilePath), n.Language)
		if packageMap[id] != nil {
			continue
		}
		existing, e := s.GetNode(ctx, id)
		if e == nil && existing.Properties[graph.PropGraphSource] == s.WriteBranch() {
			packageMap[id] = existing
			continue
		}
		owner := &graph.Node{ID: id, Name: filepath.Base(filepath.Dir(n.FilePath)), Package: filepath.Base(filepath.Dir(n.FilePath)), Type: graph.NodePackage, FilePath: n.FilePath, Language: n.Language, Properties: map[string]string{graph.PropGraphSource: s.WriteBranch()}}
		if err := s.AddNode(ctx, owner); err != nil {
			return err
		}
		packageMap[id] = owner
	}
	// Expand only known package names to find their canonical owner and members.
	packageFacts := map[string][]*graph.Node{}
	keyOf := func(n *graph.Node) string { return filepath.Dir(n.FilePath) + "\x00" + n.Package + "\x00" + n.Language }
	stableDirs := map[string]bool{}
	stablePaths := map[string]bool{}
	if len(changed) > 2 {
		for _, p := range changed[2] {
			stablePaths[p] = true
		}
		for _, p := range changed[0] {
			dir := filepath.Dir(p)
			if _, ok := stableDirs[dir]; !ok {
				stableDirs[dir] = true
			}
			if !stablePaths[p] {
				stableDirs[dir] = false
			}
		}
	}
	ensureQueue := func() error {
		if qs != nil {
			return nil
		}
		var e error
		qs, e = queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
		return e
	}
	// Reuse immutable public facts only when the collector proved every file
	// in this package changed privately. Body hashes still come from current
	// snapshot file nodes. Membership is private cache data in queue.db.
	type reusableCard struct {
		card   indexer.PackageCard
		files  []string
		readme string
	}
	reusable := map[string]reusableCard{}
	for _, owner := range packageMap {
		if owner.Language != "go" || !stableDirs[filepath.Dir(owner.FilePath)] {
			continue
		}
		key := keyOf(owner)
		if _, ok := reusable[key]; ok {
			continue
		}
		for _, prior := range old {
			if keyOf(prior) != key || prior.Properties["package_card"] == "" || prior.Properties["summary_owner"] != "" {
				continue
			}
			if err := ensureQueue(); err != nil {
				return err
			}
			scope := prior.Properties[graph.PropGraphSource]
			if scope == "" {
				scope = s.WriteBranch()
			}
			files, e := qs.CardFiles(scope, prior.ID)
			if e != nil {
				return e
			}
			if len(files) == 0 {
				continue
			}
			var card indexer.PackageCard
			if json.Unmarshal([]byte(prior.Properties["package_card"]), &card) != nil {
				continue
			}
			card.KnownBodyDigest = ""
			valid := true
			for _, path := range files {
				file, e := s.GetNode(ctx, graph.NewNodeID(string(graph.NodeFile), path, path))
				if e != nil {
					if _, testErr := s.GetNode(ctx, graph.NewNodeID(string(graph.NodeTestFile), path, path)); testErr == nil {
						continue
					}
					valid = false
					break
				}
				if e == nil {
					card.Blobs = append(card.Blobs, path+"\x00"+file.Properties["content_hash"])
				}
			}
			if !valid {
				continue
			}
			// The README body is included even when its public paragraph did
			// not change; these bytes are retained in the membership cache.
			readme, e := qs.CardREADME(scope, prior.ID)
			if e != nil {
				return e
			}
			if readme != "" {
				card.Blobs = append(card.Blobs, readme)
			}
			sort.Strings(card.Blobs)
			reusable[key] = reusableCard{card: card, files: files, readme: readme}
			break
		}
	}
	for _, owner := range packageMap {
		key := keyOf(owner)
		if _, ok := reusable[key]; ok {
			continue
		}
		if _, ok := packageFacts[key]; ok {
			continue
		}
		if owner.Package == "" {
			return fmt.Errorf("package card owner %s has no indexed package name", owner.ID)
		}
		nodes, e := s.QueryNodes(ctx, graph.NodeFilter{Package: owner.Package})
		if e != nil {
			return e
		}
		facts := []*graph.Node{}
		for _, n := range nodes {
			if filepath.Dir(n.FilePath) == filepath.Dir(owner.FilePath) && (n.Language == owner.Language || n.Language == "") {
				facts = append(facts, n)
				remember([]*graph.Node{n})
			}
		}
		packageFacts[key] = facts
	}
	groups := map[string][]*graph.Node{}
	for _, n := range packageMap {
		key := keyOf(n)
		groups[key] = append(groups[key], n)
	}
	importerDirs := map[string]bool{}
	if len(changed) > 1 {
		for _, p := range changed[1] {
			importerDirs[filepath.Dir(p)] = true
		}
	}
	now := time.Now()
	for key, owners := range groups {
		sort.Slice(owners, func(i, j int) bool { return owners[i].ID < owners[j].ID })
		target := owners[0]
		dir := filepath.Dir(target.FilePath)
		if only != "" && only != target.Package && only != filepath.ToSlash(dir) {
			continue
		}
		previous := old[target.ID]
		if previous == nil {
			previous = target
			for _, n := range old {
				if keyOf(n) == key && summaries.Record(n) != nil {
					previous = n
					break
				}
			}
		}
		var c indexer.PackageCard
		var membership []string
		var readmeBlob string
		cached := scoped && !affected[dir] && target.Properties["package_card"] != ""
		if ready, ok := reusable[key]; ok {
			c = ready.card
			membership = ready.files
			readmeBlob = ready.readme
		} else if cached {
			if err := json.Unmarshal([]byte(target.Properties["package_card"]), &c); err != nil {
				return err
			}
			c.KnownBodyDigest = target.Properties["body_digest"]
		} else {
			all := map[string]*graph.Node{}
			files := map[string]bool{}
			for _, n := range packageFacts[key] {
				all[n.ID] = n
				files[n.FilePath] = true
			}
			for _, n := range owners {
				all[n.ID] = n
				files[n.FilePath] = true
			}
			if target.Language == "typescript" || target.Language == "javascript" {
				for _, p := range summaries.Files(roots, dir) {
					files[p] = true
				}
			}
			for path := range files {
				if target.Language == "go" {
					// Go declarations already carry the package index. Fetch only
					// file metadata by its stable parser ID, not every declaration
					// (and duplicate card) in each file for a second time.
					file, e := s.GetNode(ctx, graph.NewNodeID(string(graph.NodeFile), path, path))
					if e != nil {
						file, e = s.GetNode(ctx, graph.NewNodeID(string(graph.NodeTestFile), path, path))
					}
					if e == nil {
						all[file.ID] = file
						continue
					}
				}
				nodes, e := byFile(path)
				if e != nil {
					return e
				}
				for _, n := range nodes {
					if n.Language == target.Language || n.Language == "" {
						all[n.ID] = n
					}
				}
			}
			facts := make([]*graph.Node, 0, len(all))
			for _, n := range all {
				facts = append(facts, n)
			}
			var readme string
			for _, root := range roots {
				for _, name := range []string{"README.md", "README", "readme.md"} {
					if b, e := committedCardREADME(ctx, s, root, dir, name); e == nil {
						readme = string(b)
						break
					}
				}
				if readme != "" {
					break
				}
			}
			var prior indexer.PackageCard
			_ = json.Unmarshal([]byte(previous.Properties["package_card"]), &prior)
			importers := prior.Importers
			if !scoped || previous.Properties["package_card"] == "" || importerDirs[dir] {
				importers = nil
				for _, node := range facts {
					if !summaries.IsPackage(node) && node.Type != graph.NodeFile {
						continue
					}
					edges, e := s.GetEdges(ctx, node.ID, graph.EdgeImports)
					if e != nil {
						return e
					}
					for _, edge := range edges {
						if edge.TargetID != node.ID {
							continue
						}
						if source, e := s.GetNode(ctx, edge.SourceID); e == nil && (filepath.Dir(source.FilePath) != dir || source.Package != target.Package) {
							importers = append(importers, source.Package)
						}
					}
				}
			}
			c = indexer.BuildPackageCard(facts, readme, importers)
			if target.Language == "go" {
				for path := range files {
					if path != "" {
						membership = append(membership, path)
					}
				}
				sort.Strings(membership)
				for _, blob := range c.Blobs {
					if strings.HasPrefix(blob, "README\x00") {
						readmeBlob = blob
						break
					}
				}
			}
		}
		if len(membership) > 0 {
			if err := ensureQueue(); err != nil {
				return err
			}
			if err := qs.SetCardFiles(s.WriteBranch(), target.ID, membership, readmeBlob); err != nil {
				return err
			}
		}
		encoded, _ := json.Marshal(c)
		fields := packageCardFields{card: string(encoded), surface: c.SurfaceDigest(), body: c.BodyDigest()}
		if primary {
			if err := summaries.Publish(ctx, s, qs, s.WriteBranch(), modelKey(cfg), target, previous, c, now, enabled, force, cfg.Agents.Summaries); err != nil {
				return err
			}
			// Compatibility queue markers never drive a model call; the bounded lane
			// owns refresh intent. Fingerprint only the public surface, not file bodies.
			if enabled {
				decision := indexer.DecideSummary(c, summaries.Record(previous), indexer.SummaryPromptVersion, modelKey(cfg), now)
				if decision.Queue || force {
					if err := enqueueModelJob(qs, queue.JobServiceSummary, s.WriteBranch(), dir, modelKey(cfg), []*graph.Node{{ID: c.SurfaceDigest(), FilePath: target.FilePath}}, force); err != nil {
						return err
					}
				}
			}
		} else {
			if err := writeBranchCard(ctx, s, target, fields, ""); err != nil {
				return err
			}
		}
		for _, n := range owners[1:] {
			if !primary {
				if err := writeBranchCard(ctx, s, n, fields, target.ID); err != nil {
					return err
				}
				continue
			}
			props := maps.Clone(n.Properties)
			if props == nil {
				props = map[string]string{}
			}
			if n.Properties["package_card"] == fields.card && n.Properties["surface_digest"] == fields.surface && n.Properties["summary_owner"] == target.ID {
				continue
			}
			props["package_card"] = fields.card
			props["surface_digest"] = fields.surface
			props["body_digest"] = fields.body
			props["summary_owner"] = target.ID
			if !maps.Equal(n.Properties, props) {
				copy := *n
				copy.Properties = props
				if err := s.UpdateNode(ctx, &copy); err != nil {
					return err
				}
			}
		}
	}
	if qs != nil && policyChanged {
		return qs.SetSummaryPolicy(s.WriteBranch(), policy)
	}
	return nil
}

type packageCardFields struct{ card, surface, body string }

func writeBranchCard(ctx context.Context, s packageStore, n *graph.Node, fields packageCardFields, owner string) error {
	if n.Properties[graph.PropGraphSource] != s.WriteBranch() {
		return fmt.Errorf("refusing fallback package write %s", n.ID)
	}
	props := maps.Clone(n.Properties)
	if props == nil {
		props = map[string]string{}
	}
	for _, key := range []string{"summary_record", "summary_text", "summary_version", "summary_surface_digest", "summary_body_digest", "prompt_version", "model", "generated_at", "stale", "stale_since", "surface_delta", "approximate", "summary_owner"} {
		delete(props, key)
	}
	if owner != "" && n.Properties["package_card"] == fields.card && n.Properties["surface_digest"] == fields.surface && n.Properties["summary_owner"] == owner && n.Properties["summary_text"] == "" && n.Properties["summary_record"] == "" && n.Properties["approximate"] == "" {
		return nil
	}
	props["package_card"] = fields.card
	props["surface_digest"] = fields.surface
	props["body_digest"] = fields.body
	if owner != "" {
		props["summary_owner"] = owner
	}
	if maps.Equal(n.Properties, props) {
		return nil
	}
	copy := *n
	copy.Properties = props
	return s.UpdateNode(ctx, &copy)
}

func enqueueModelJob(qs *queue.Store, kind queue.JobType, scope, pkg, model string, nodes []*graph.Node, force bool) error {
	key := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x001\x00%s", kind, scope, pkg, model, indexer.SummaryDigest(nodes))
	if force {
		key += fmt.Sprintf("\x00%d", time.Now().UnixNano())
	}
	return qs.EnqueueBatch([]*queue.Job{{Type: kind, Scope: scope, Package: pkg,
		ContentHash: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(key))), Priority: 50, MaxRetries: 3}})
}

func modelKey(cfg *config.Config) string { return cfg.Agents.LLMProvider + "\x00" + cfg.Agents.Model }

// queueModelWork only persists intent. It never constructs an LLM client.
func queueModelWork(ctx context.Context, cfg *config.Config, store *embedded.BranchStore, roots []string, changes ...[]string) error {
	if !cfg.Agents.AutoLink && (len(changes) != 0 || !cfg.Agents.AutoSummarize) {
		return nil
	}
	if !primaryPackageScope(ctx, roots, store.WriteBranch()) {
		return nil
	}
	// Legacy explicit callers have no changed-path contract. Sync/watch always
	// pass it and publish cards separately; this compatibility path is not hot.
	if len(changes) == 0 && cfg.Agents.AutoSummarize {
		if err := publishPackageCards(ctx, cfg, store, roots, nil, false, ""); err != nil {
			return err
		}
	}
	if !cfg.Agents.AutoLink {
		return nil
	}
	if len(changes) > 0 && len(changes[0]) == 0 {
		return nil
	}
	generation, err := store.Generation(ctx)
	if err != nil {
		return err
	}
	qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
	if err != nil {
		return err
	}
	defer qs.Close()
	return enqueueModelJob(qs, queue.JobLLMLink, store.WriteBranch(), "", modelKey(cfg), []*graph.Node{{ID: fmt.Sprint(generation), FilePath: "code-generation"}}, false)
}

func openModelStore(cfg *config.Config) (*embedded.BranchStore, error) {
	paths := repoPaths(cfg)
	scope := gitutil.DetectBranch(paths)
	if !defaultModelScope(paths, scope) {
		return nil, fmt.Errorf("model enrichment requires the default branch checkout")
	}
	s, _, err := openBranchStore(cfg)
	return s, err
}

// drainModelJobs processes only the requested scope/type/package. Other jobs
// remain pending; errors are persisted and returned to the on-demand caller.
func drainModelJobs(ctx context.Context, qs *queue.Store, kind queue.JobType, scope, only string, handle func(*queue.Job) error) error {
	if err := qs.RecoverStalled(); err != nil {
		return err
	}
	for {
		jobs, err := qs.DequeueMatching(1, []queue.JobType{kind}, func(j *queue.Job) bool { return j.Scope == scope && (only == "" || j.Package == only) })
		if err != nil {
			return err
		}
		if len(jobs) == 0 {
			return nil
		}
		job := jobs[0]
		if err := handle(job); err != nil {
			_ = qs.Fail(job.ID, err.Error())
			_ = qs.Requeue(job.ID)
			return err
		}
		if err := qs.Complete(job.ID, nil); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

type packageSummaryRequest struct {
	Package string
	Force   bool
}

func newSummarizeCmd() *cobra.Command {
	var only string
	var force bool
	cmd := &cobra.Command{Use: "summarize", Short: "Refresh package summaries on the default branch within configured budgets", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := commandConfig(cmd.Context())
		if err != nil {
			return err
		}
		if cmd.Context().Value(daemonOwnerKey{}) == nil {
			if client, e := daemon.Discover(cfg.ResolveDBPath(dbPath)); e == nil && client != nil {
				payload, _ := json.Marshal(packageSummaryRequest{Package: only, Force: force})
				root := ""
				if paths := repoPaths(cfg); len(paths) > 0 {
					root = paths[0]
				}
				response, e := client.Call(cmd.Context(), daemon.Request{Operation: "summarize", ViewRoot: root, Payload: payload})
				if e != nil {
					return e
				}
				var out string
				if e = json.Unmarshal(response.Payload, &out); e != nil {
					return e
				}
				fmt.Fprint(cmd.OutOrStdout(), out)
				return nil
			}
		}
		if !defaultModelScope(repoPaths(cfg), gitutil.DetectBranch(repoPaths(cfg))) {
			return fmt.Errorf("summaries require the default branch checkout")
		}
		var s *embedded.BranchStore
		if owner, ok := cmd.Context().Value(daemonOwnerKey{}).(*daemonOwner); ok {
			s = owner.graph.View(gitutil.DetectBranch(repoPaths(cfg)), []string{gitutil.DetectBranch(repoPaths(cfg))})
		} else {
			s, err = openModelStore(cfg)
			if err != nil {
				return err
			}
		}
		defer s.Close()
		copy := *cfg
		copy.Agents.AutoSummarize = true
		err = func() error {
			if owner, ok := cmd.Context().Value(daemonOwnerKey{}).(*daemonOwner); ok {
				owner.write.Lock()
				defer owner.write.Unlock()
			}
			previous, e := savedPackages(cmd.Context(), s)
			if e != nil {
				return e
			}
			return publishPackageCards(cmd.Context(), &copy, s, repoPaths(cfg), previous, force, only)
		}()
		if err != nil {
			return err
		}
		due, err := refreshPackageSummaries(cmd.Context(), &copy, s, only)
		if err != nil {
			return err
		}
		// An explicit request may wait for the short settle interval, but never
		// sleeps through debounce, hourly limits or daily budgets.
		if !due.IsZero() && time.Until(due) > 0 && time.Until(due) <= time.Duration(cfg.Agents.Summaries.Defaults().SettleSeconds)*time.Second {
			timer := time.NewTimer(time.Until(due))
			defer timer.Stop()
			select {
			case <-cmd.Context().Done():
				return cmd.Context().Err()
			case <-timer.C:
			}
			due, err = refreshPackageSummaries(cmd.Context(), &copy, s, only)
		}
		if !due.IsZero() {
			fmt.Fprintf(cmd.OutOrStdout(), "Package summaries queued until %s\n", due.UTC().Format(time.RFC3339))
		}
		return err
	}}
	cmd.Flags().StringVar(&only, "package", "", "limit to a package name or directory")
	cmd.Flags().BoolVar(&force, "force", false, "bypass freshness/debounce; preserve caps and budget")
	return cmd
}

func refreshPackageSummaries(ctx context.Context, cfg *config.Config, s *embedded.BranchStore, only string) (time.Time, error) {
	if owner, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
		owner.summaryModels.Lock()
		defer owner.summaryModels.Unlock()
	}
	if !defaultModelScope(repoPaths(cfg), s.WriteBranch()) {
		return time.Time{}, nil
	}
	qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
	if err != nil {
		return time.Time{}, err
	}
	defer qs.Close()
	// The CLI owns the database exclusively; the daemon shares its publication
	// mutex with code jobs only around the final generation/digest check + swap.
	guard := func() func() { return func() {} }
	if owner, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
		guard = func() func() { owner.write.Lock(); return owner.write.Unlock }
	}
	selected := ""
	if only != "" {
		packages, e := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodePackage})
		if e != nil {
			return time.Time{}, e
		}
		for _, n := range packages {
			if n.Package == only || filepath.ToSlash(filepath.Dir(n.FilePath)) == only {
				if n.Properties["summary_record"] != "" || n.Properties["summary_owner"] == "" {
					selected = n.ID
					break
				}
			}
		}
		if selected == "" {
			return time.Time{}, fmt.Errorf("package %q not found", only)
		}
	}
	return summaries.Refresh(ctx, s, qs, s.WriteBranch(), modelKey(cfg), selected, cfg.Agents.Summaries, time.Now, guard, func() (llm.Client, error) { return createLLMClient(cfg) })
}

func newEnrichmentRunCmd() *cobra.Command {
	return &cobra.Command{Use: "run", Short: "Process queued document and image enrichment on the default branch", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			store, err := openModelStore(cfg)
			if err != nil {
				return err
			}
			defer store.Close()
			provider, err := docs.DetectProvider(cfg)
			if err != nil {
				return err
			}
			if provider == nil {
				return fmt.Errorf("no docs provider available; enrichment remains queued")
			}
			cache, err := docs.OpenCache(filepath.Join(cfg.ConfigDir, "docs.db"))
			if err != nil {
				return err
			}
			defer cache.Close()
			log := func(f string, a ...any) { fmt.Fprintf(cmd.OutOrStdout(), f+"\n", a...) }
			warn := func(f string, a ...any) { fmt.Fprintf(cmd.ErrOrStderr(), f+"\n", a...) }
			return runQueueEnrichment(ctx(cmd), cfg, store, provider, cache, log, warn, true)
		}}
}
