package cli

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/worker"
)

// prepareWorkerOwners opens all owners before publishing sockets. Failure
// closes everything already opened. Sync callbacks receive owner context;
// they must use ownerSyncStore and must not reopen the database.
func prepareWorkerOwners(ctx context.Context, projects []worker.Project,
	index func(context.Context, *config.Config, []string) error,
	meetings func(context.Context, *config.Config) error,
) (*worker.InProcessRunner, func(), error) {
	owners := map[string]*daemonOwner{}
	closeAll := func() {
		for _, o := range owners {
			o.Close()
		}
	}
	for _, p := range projects {
		cfg, err := config.LoadFile(filepath.Join(p.ConfigDir, config.ProjectConfigFile), p.Root)
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("project %s: %w", p.Name, err)
		}
		o, err := openDaemonOwner(cfg)
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("project %s: %w", p.Name, err)
		}
		o.index = index
		o.meetings = meetings
		owners[p.ConfigDir] = o
		o.vectors, err = openVectorStore(o.cfg, vectorGraphView(o.graph), o.graph.WriteBranch(), nil)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		if o.vectors != nil {
			if _, err := o.vectors.Load(); err != nil {
				closeAll()
				return nil, nil, err
			}
		}
	}
	for _, o := range owners {
		if err := o.serve(ctx); err != nil {
			closeAll()
			return nil, nil, err
		}
	}
	runner := &worker.InProcessRunner{
		QueueChange: func(ctx context.Context, p worker.Project, root, path string) error {
			o := owners[p.ConfigDir]
			if o == nil {
				return fmt.Errorf("project owner not found")
			}
			_, err := o.scheduler.Submit(ctx, root, daemon.Request{Operation: "index", ViewRoot: root, Paths: []string{path}})
			return err
		},
		Index: func(ctx context.Context, p worker.Project) error {
			o := owners[p.ConfigDir]
			if o == nil {
				return fmt.Errorf("project owner not found")
			}
			_, err := o.handle(ctx, daemon.Request{Operation: "index"})
			return err
		},
		EnrichMeetings: func(ctx context.Context, p worker.Project) error {
			o := owners[p.ConfigDir]
			if o == nil {
				return fmt.Errorf("project owner not found")
			}
			if meetings == nil {
				return fmt.Errorf("meeting handler not configured")
			}
			_, err := o.handle(ctx, daemon.Request{Operation: "meetings"})
			return err
		},
	}
	return runner, closeAll, nil
}
