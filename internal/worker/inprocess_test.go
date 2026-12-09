package worker

import (
	"context"
	"testing"
)

func TestInProcessRunnerRecoversAndContinues(t *testing.T) {
	calls := 0
	runner := InProcessRunner{Index: func(context.Context, Project) error {
		calls++
		if calls == 1 {
			panic("parse fixture")
		}
		return nil
	}}
	if err := runner.Sync(context.Background(), Project{Name: "one"}); err == nil {
		t.Fatal("panic not reported")
	}
	if err := runner.Sync(context.Background(), Project{Name: "two"}); err != nil {
		t.Fatal(err)
	}
	if err := runner.Meetings(context.Background(), Project{}); err == nil {
		t.Fatal("missing handler silently accepted")
	}
}
