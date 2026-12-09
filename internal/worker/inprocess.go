package worker

import (
	"context"
	"fmt"
)

// InProcessRunner supplies CLI-owned operations to the supervisor without
// creating a worker -> cli import cycle. Each owner has its own handles; no
// process-wide chdir or configuration mutation is needed on the sync path.
type InProcessRunner struct {
	Index          func(context.Context, Project) error
	EnrichMeetings func(context.Context, Project) error
	QueueChange    func(context.Context, Project, string, string) error
}

func (r InProcessRunner) Change(ctx context.Context, p Project, root, path string) error {
	return runProtected(ctx, p, func(ctx context.Context, p Project) error {
		if r.QueueChange == nil {
			return fmt.Errorf("no code-lane queue configured")
		}
		return r.QueueChange(ctx, p, root, path)
	})
}

func runProtected(ctx context.Context, p Project, fn func(context.Context, Project) error) (err error) {
	if fn == nil {
		return fmt.Errorf("no in-process handler for project %s", p.Name)
	}
	defer func() {
		if value := recover(); value != nil {
			err = fmt.Errorf("project %s handler panicked: %v", p.Name, value)
		}
	}()
	return fn(ctx, p)
}
func (r InProcessRunner) Sync(ctx context.Context, p Project) error {
	return runProtected(ctx, p, r.Index)
}
func (r InProcessRunner) Meetings(ctx context.Context, p Project) error {
	return runProtected(ctx, p, r.EnrichMeetings)
}

var _ Runner = InProcessRunner{}
