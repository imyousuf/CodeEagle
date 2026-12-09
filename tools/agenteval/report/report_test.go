package report

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/tools/agenteval/grade"
)

func TestPairedReportFixture(t *testing.T) {
	rows, e := readJSONL[grade.Result]("testdata/graded.jsonl")
	if e != nil {
		t.Fatal(e)
	}
	r, e := Build(rows, 10000, 42)
	if e != nil {
		t.Fatal(e)
	}
	found := false
	for _, v := range r.Intervals {
		if v.Arm == "B-cli" && v.Group == "relations" && v.Metric == "turns" {
			found = true
			if v.N != 2 || v.Mean != -4 || v.Low != -6 || v.High != -2 {
				t.Fatalf("%+v", v)
			}
		}
	}
	if !found {
		t.Fatal("missing interval")
	}
	for _, d := range r.Differences {
		if d.QID == "q1" && d.Metric == "turns" && (d.A != 12 || d.B != 6 || d.Reps != 2) {
			t.Fatal(d)
		}
	}
	dir := t.TempDir()
	if e = Write(dir, r); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(dir, "report.md"))
	if e != nil || !strings.Contains(string(b), "[-6.0000, -2.0000]") {
		t.Fatal(string(b), e)
	}
	rows[0].Error = "failed"
	r, e = Build(rows, 1000, 42)
	if e != nil || len(r.Excluded) != 1 {
		t.Fatal(r, e)
	}
	if _, e = Build(append(rows, rows[0]), 1000, 42); e == nil {
		t.Fatal("duplicate accepted")
	}
}
func TestDryRunCLI(t *testing.T) {
	root, e := filepath.Abs("../../..")
	if e != nil {
		t.Fatal(e)
	}
	var out bytes.Buffer
	e = CLI(context.Background(), "agent", []string{"--dry-run", "--arms", "A,B-cli,B-mcp", "--reps", "1", "--set", filepath.Join(root, "eval/questions/ce-smoke.jsonl"), "--eval-config", filepath.Join(root, "eval/config.yaml"), "--prompts", filepath.Join(root, "eval/prompts"), "--mcp-template", filepath.Join(root, "eval/mcp-codeeagle.json")}, &out)
	if e != nil {
		t.Fatal(e)
	}
	if strings.Count(out.String(), "--safe-mode") != 12 || strings.Contains(out.String(), "--bare") {
		t.Fatal(out.String())
	}
}
func TestBootstrapConstant(t *testing.T) {
	m, l, h := Bootstrap([]float64{2, 2, 2}, 1000, 9)
	if m != 2 || l != 2 || h != 2 {
		t.Fatal(m, l, h)
	}
}
