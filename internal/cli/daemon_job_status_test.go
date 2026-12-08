package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
)

func TestDaemonResponsesExposeJobDiagnostics(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{ConfigDir: root, Graph: config.GraphConfig{DBPath: filepath.Join(root, "db")}, Repositories: []config.RepositoryConfig{{Path: root}}}
	o, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	ctx := context.Background()
	job := daemon.JobState{View: root, Requested: 2, Completed: 2, BackgroundFailures: 3, BackgroundError: "provider unavailable", BackgroundRetryAt: time.Now().Add(time.Minute), PendingEmbeddings: 4, FileErrors: []daemon.FileError{{Path: "bad.go", Message: "parse error"}}}
	if err := o.graph.SaveJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	reply, err := o.handle(ctx, daemon.Request{Operation: "status", ViewRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	if reply.BackgroundFailures != 3 || reply.BackgroundError != job.BackgroundError || !reply.BackgroundRetryAt.Equal(job.BackgroundRetryAt) || reply.FileErrorCount != 1 || reply.FileErrors[0].Path != "bad.go" || reply.PendingEmbeddings != 4 {
		t.Fatalf("lost job diagnostics: %+v", reply)
	}
	var out bytes.Buffer
	printDaemonJobStatus(&out, reply)
	for _, want := range []string{"Background failures: 3", "provider unavailable", "File errors: 1", "bad.go: parse error", "Pending embedding checks: 4"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("status missing %q: %s", want, &out)
		}
	}
}
