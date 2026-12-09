package cli

import (
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/transcript"
	"github.com/imyousuf/CodeEagle/pkg/jev"
	"io"
	"strings"
)

func commandMeetingStore(ctx context.Context, cfg *config.Config) (*embedded.BranchStore, error) {
	if o, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
		return o.graph.View(embedded.MeetingScope, []string{embedded.MeetingScope}), nil
	}
	lock, err := daemon.WriteLock(ctx, cfg.ResolveDBPath(dbPath))
	if err != nil {
		return nil, err
	}
	s, err := openMeetingStore(cfg)
	if err != nil {
		lock.Close()
		return nil, err
	}
	s.OnClose(lock.Close)
	return s, nil
}
func commandRelateMeetings(ctx context.Context, cfg *config.Config, s *embedded.BranchStore, out io.Writer) {
	if o, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner); ok {
		log := func(f string, a ...any) { fmt.Fprintf(out, "\n"+f+"\n", a...) }
		if o.vectors != nil {
			autoRelations(ctx, cfg, s, repoPaths(cfg), o.vectors, log, log)
		} else {
			autoRelations(ctx, cfg, s, repoPaths(cfg), nil, log, log)
		}
		return
	}
	relateNewMeetings(ctx, cfg, s, out)
}
func commandTopicRelater(ctx context.Context, cfg *config.Config, tc config.TranscriptsConfig, s *embedded.BranchStore, setup relaterSetup) (*transcript.TopicRelater, func(), error) {
	o, ok := ctx.Value(daemonOwnerKey{}).(*daemonOwner)
	if !ok {
		return newTopicRelater(cfg, tc, s, setup)
	}
	noop := func() {}
	key := strings.TrimSpace(tc.JevAPIKey)
	if key == "" {
		return nil, noop, nil
	}
	var options []jev.Option
	if tc.JevModel != "" {
		options = append(options, jev.WithModel(tc.JevModel))
	}
	client, err := jev.New(key, options...)
	if err != nil {
		return nil, noop, fmt.Errorf("topic decision model: %w", err)
	}
	opts := transcript.RelaterOptions{NearestK: setup.nearest, Concurrency: setup.concurrency, Log: setup.log}
	if vs := o.vectors; vs != nil && vs.Embedder() != nil {
		opts.Vectors = vs.Vector
		opts.Embed = func(ctx context.Context, text string) ([]float32, error) {
			v, err := vs.Embedder().Embed(ctx, []string{text})
			if err != nil {
				return nil, err
			}
			if len(v) != 1 {
				return nil, fmt.Errorf("embedded %d texts, want 1", len(v))
			}
			return v[0], nil
		}
	} else if setup.log != nil {
		setup.log("Note: no vector index open; topics are related by co-occurrence and the tree only")
	}
	return transcript.NewTopicRelater(s, client, opts), noop, nil
}
