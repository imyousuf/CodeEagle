package cli

import (
	"bytes"
	"context"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/spf13/cobra"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDaemonCommandRoutingAndSync(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "src")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "hello.go"), []byte("package hello\nfunc Visible() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: filepath.Join(root, "config"), Graph: config.GraphConfig{DBPath: filepath.Join(root, "db")}, Repositories: []config.RepositoryConfig{{Path: source}}, Languages: []string{"go"}}
	if err := os.Mkdir(cfg.ConfigDir, 0700); err != nil {
		t.Fatal(err)
	}
	owner, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	run := func(cmd *cobra.Command, args ...string) (string, error) {
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetContext(context.WithValue(context.Background(), commandConfigKey{}, cfg))
		returnOut := func() (string, error) { err := cmd.RunE(cmd, args); return out.String(), err }
		return returnOut()
	}
	if out, err := run(newSyncCmd()); err != nil {
		t.Fatalf("sync over socket: %v\n%s", err, out)
	}
	query := newQueryCmd()
	if err := query.Flags().Set("name", "Visible"); err != nil {
		t.Fatal(err)
	}
	remote, err := run(query)
	if err != nil || !strings.Contains(remote, "Visible") {
		t.Fatalf("query over socket: %q %v", remote, err)
	}
	if out, err := run(newStatusCmd()); err != nil || !strings.Contains(out, "Total nodes:") {
		t.Fatalf("status: %q %v", out, err)
	}
	// Borrowed meeting and code handles leave the owner usable when closed.
	ctx := context.WithValue(context.Background(), daemonOwnerKey{}, owner)
	meeting, err := commandMeetingStore(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := meeting.AddNode(ctx, &graph.Node{ID: "meeting", Type: graph.NodeMeeting, Name: "Meeting"}); err != nil {
		t.Fatal(err)
	}
	meeting.Close()
	if _, err := transcriptDocuments(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	client, err := daemon.Discover(cfg.Graph.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Call(ctx, daemon.Request{Operation: "ping"}); err != nil {
		t.Fatal(err)
	}
	owner.Close()
	query = newQueryCmd()
	query.Flags().Set("name", "Visible")
	direct, err := run(query)
	if err != nil || direct != remote {
		t.Fatalf("direct/remote differ: %v\n%s\n%s", err, direct, remote)
	}
}
