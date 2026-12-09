package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/imyousuf/CodeEagle/internal/answer"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/python"
	"github.com/imyousuf/CodeEagle/internal/parser/terraform"
	"github.com/imyousuf/CodeEagle/internal/parser/typescript"
	yamlparse "github.com/imyousuf/CodeEagle/internal/parser/yaml"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
)

const goEnvSrc = `package api

import (
	"os"

	"github.com/spf13/viper"
)

func load() string {
	// os.Getenv("COMMENTED_OUT")
	id := os.Getenv("CUSTOMER_ID")
	port, _ := os.LookupEnv("PORT")
	host := viper.GetString("customer.id")
	viper.SetDefault("customer.id", "fallback")
	_ = viper.BindEnv("customer.id", "CUSTOMER_ID")
	_, _ = port, host
	return id
}
`

const pyEnvSrc = `import os
from pydantic_settings import BaseSettings

class Settings(BaseSettings):
    customer_id: str = "anon"

    class Config:
        env_prefix = "APP_"

def read():
    # os.getenv("COMMENTED_OUT")
    return os.getenv("PORT", "8080"), os.environ["REGION"], os.environ.get("DEBUG", "0")
`

const tsEnvSrc = `export const id = process.env.CUSTOMER_ID ?? "anon";
export const mode = import.meta.env.MODE || "development";
export const region = process.env["AWS_REGION"];
const quoted = "process.env.NOT_REAL";
// process.env.COMMENTED_OUT
`

const composeEnvSrc = `services:
  api:
    environment:
      CUSTOMER_ID: abc
      PORT: "8080"
  worker:
    environment:
      - DEBUG=1
      - REGION
`

const k8sEnvSrc = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
        - name: api
          env:
            - name: CUSTOMER_ID
              value: "abc"
            - name: OPTIONAL
              valueFrom:
                secretKeyRef:
                  name: s
                  key: k
`

const helmEnvSrc = `env:
  - name: CUSTOMER_ID
    value: {{ .Values.customerId | default "anon" | quote }}
`

const workflowEnvSrc = `name: build
on: push
env:
  CUSTOMER_ID: root-default
jobs:
  test:
    runs-on: ubuntu-latest
    env:
      PORT: "8080"
    steps:
      - name: run
        run: echo
        env:
          DEBUG: "1"
`

const dotenvSrc = `CUSTOMER_ID=abc
export PORT="8080"
# COMMENTED_OUT=nope
`

const tfEnvSrc = `variable "customer_id" {
  type    = string
  default = "anon"
}

resource "aws_lambda_function" "api" {
  environment = {
    CUSTOMER_ID = "from-env-map"
  }
}

resource "kubernetes_deployment" "api" {
  spec {
    template {
      spec {
        container {
          env {
            name  = "PORT"
            value = "8080"
          }
        }
      }
    }
  }
}

# get_env("COMMENTED_OUT", "nope")
`

const tgEnvSrc = `inputs = {
  region = get_env("AWS_REGION", "us-east-1")
}
`

const tfvarsSrc = `image_tag = "v1"
`

func TestEnvMatchFuzzy(t *testing.T) {
	for _, q := range []string{"customer_id", "customerId", "customer-id", "CUSTOMER_ID"} {
		if !envMatch(q, "CUSTOMER_ID") || !envMatch(q, "APP_CUSTOMER_ID") || !envMatch(q, "TF_VAR_customer_id", "customer_id") {
			t.Fatalf("%s did not match customer id forms", q)
		}
	}
	if envMatch("customer_id", "PORT") || envMatch("customer_id", "CUSTOMER") || envMatch("customer_id", "DEBUG") {
		t.Fatal("customer_id matched an unrelated key")
	}
	if !envMatch("customer", "CUSTOMER_ID") {
		t.Fatal("customer should fuzzy-match CUSTOMER_ID")
	}
}

func TestExtractors(t *testing.T) {
	goNodes := golang.Extract("api/main.go", []byte(goEnvSrc))
	assertHit(t, goNodes, "env_read", "CUSTOMER_ID", "os.Getenv", "")
	assertHit(t, goNodes, "env_read", "PORT", "os.LookupEnv", "")
	assertHit(t, goNodes, "env_read", "CUSTOMER_ID", "viper.GetString", "")
	assertHit(t, goNodes, "env_read", "CUSTOMER_ID", "viper.SetDefault", "fallback")
	assertHit(t, goNodes, "env_read", "CUSTOMER_ID", "viper.BindEnv", "")
	assertAbsent(t, goNodes, "COMMENTED_OUT")
	if golang.Extract("bad.go", []byte("package {")) != nil {
		t.Fatal("invalid Go returned nodes")
	}
	alias := golang.Extract("p.go", []byte("package p\nimport o \"os\"\nfunc f(){ o.Getenv(\"REGION\") }\n"))
	assertHit(t, alias, "env_read", "REGION", "os.Getenv", "")

	pyNodes := python.Extract("api/settings.py", []byte(pyEnvSrc))
	assertHit(t, pyNodes, "env_read", "APP_CUSTOMER_ID", "pydantic", "anon")
	assertHit(t, pyNodes, "env_read", "PORT", "os.getenv", "8080")
	assertHit(t, pyNodes, "env_read", "REGION", "os.environ", "")
	assertHit(t, pyNodes, "env_read", "DEBUG", "os.environ.get", "0")
	assertAbsent(t, pyNodes, "COMMENTED_OUT")

	tsNodes := typescript.Extract("web/env.ts", []byte(tsEnvSrc))
	assertHit(t, tsNodes, "env_read", "CUSTOMER_ID", "process.env", "anon")
	assertHit(t, tsNodes, "env_read", "MODE", "import.meta.env", "development")
	assertHit(t, tsNodes, "env_read", "AWS_REGION", "process.env", "")
	assertAbsent(t, tsNodes, "NOT_REAL")
	assertAbsent(t, tsNodes, "COMMENTED_OUT")

	compose := yamlparse.Extract("deploy/compose.yaml", []byte(composeEnvSrc))
	assertHit(t, compose, "env_def", "CUSTOMER_ID", "compose", "abc")
	assertHit(t, compose, "env_def", "PORT", "compose", "8080")
	assertHit(t, compose, "env_def", "DEBUG", "compose", "1")
	assertHit(t, compose, "env_def", "REGION", "compose", "")

	k8s := yamlparse.Extract("deploy/app.yaml", []byte(k8sEnvSrc))
	assertHit(t, k8s, "env_def", "CUSTOMER_ID", "k8s", "abc")
	assertHit(t, k8s, "env_def", "OPTIONAL", "k8s", "")

	helm := yamlparse.Extract("charts/api/templates/deploy.yaml", []byte(helmEnvSrc))
	assertHit(t, helm, "env_def", "CUSTOMER_ID", "helm", "anon")

	wf := yamlparse.Extract(".github/workflows/ci.yml", []byte(workflowEnvSrc))
	assertHit(t, wf, "env_def", "CUSTOMER_ID", "workflow", "root-default")
	assertHit(t, wf, "env_def", "PORT", "workflow", "8080")
	assertHit(t, wf, "env_def", "DEBUG", "workflow", "1")

	dotenv := yamlparse.ExtractDotEnv(".env", []byte(dotenvSrc))
	assertHit(t, dotenv, "env_def", "CUSTOMER_ID", "dotenv", "abc")
	assertHit(t, dotenv, "env_def", "PORT", "dotenv", "8080")
	assertAbsent(t, dotenv, "COMMENTED_OUT")

	tf := terraform.Extract("infra/main.tf", []byte(tfEnvSrc))
	assertHit(t, tf, "env_def", "TF_VAR_customer_id", "terraform", "anon")
	assertHit(t, tf, "env_def", "CUSTOMER_ID", "terraform", "from-env-map")
	assertHit(t, tf, "env_def", "PORT", "terraform", "8080")
	assertAbsent(t, tf, "COMMENTED_OUT")

	tg := terraform.Extract("infra/terragrunt.hcl", []byte(tgEnvSrc))
	assertHit(t, tg, "env_read", "AWS_REGION", "terragrunt", "us-east-1")

	tfvars := terraform.Extract("infra/terraform.tfvars", []byte(tfvarsSrc))
	assertHit(t, tfvars, "env_def", "TF_VAR_image_tag", "terraform", "v1")
}

func TestConfigPrintsDefinitionsReadsAndDefaults(t *testing.T) {
	ctx, store, root := configRepo(t)
	data, text := runConfig(t, ctx, store, ConfigRequest{Target: "customer_id"})
	if data.Entries[0].Total < 8 {
		t.Fatalf("hits %d\n%s", data.Entries[0].Total, text)
	}
	if utf8.RuneCountInString(text) > answer.DefaultBudget {
		t.Fatalf("default budget %d, got %d\n%s", answer.DefaultBudget, utf8.RuneCountInString(text), text)
	}
	if strings.Contains(text, "+") && strings.Contains(text, "more:") {
		t.Fatalf("small fixture was truncated\n%s", text)
	}
	defPart, readPart, ok := strings.Cut(text, "\nreads:\n")
	if !ok || !strings.Contains(defPart, "\ndefinitions:\n") {
		t.Fatalf("sections\n%s", text)
	}
	for _, want := range []string{
		"deploy/compose.yaml", "default=abc", "compose",
		"deploy/app.yaml", "k8s",
		"charts/api/templates/deploy.yaml", "helm", "default=anon",
		".github/workflows/ci.yml", "workflow", "default=root-default",
		".env", "dotenv",
		"infra/main.tf", "TF_VAR_customer_id", "default=anon", "from-env-map",
	} {
		if !strings.Contains(defPart, want) {
			t.Fatalf("definitions missing %q\n%s", want, defPart)
		}
	}
	for _, want := range []string{
		"api/main.go", "os.Getenv", "viper.GetString", "viper.SetDefault", "default=fallback",
		"api/settings.py", "pydantic", "APP_CUSTOMER_ID", "default=anon",
		"web/env.ts", "process.env", "default=anon",
	} {
		if !strings.Contains(readPart, want) {
			t.Fatalf("reads missing %q\n%s", want, readPart)
		}
	}
	if strings.Contains(defPart, "api/main.go") || strings.Contains(readPart, "deploy/compose.yaml") {
		t.Fatal("definitions and reads crossed")
	}
	if strings.Contains(text, "COMMENTED_OUT") || strings.Contains(text, "NOT_REAL") {
		t.Fatal(text)
	}
	for _, h := range data.Entries[0].Hits {
		if h.FilePath == "" || strings.Contains(h.FilePath, root) {
			t.Fatalf("path not repo-relative: %+v", h)
		}
		if strings.Contains(text, h.FilePath) && filepath.IsAbs(h.FilePath) {
			t.Fatal(h.FilePath)
		}
	}
	raw, _ := json.Marshal(data)
	if strings.Contains(string(raw), `"id":`) {
		t.Fatalf("json leaked an id: %s", raw)
	}

	port, portText := runConfig(t, ctx, store, ConfigRequest{Target: "PORT"})
	for _, want := range []string{"os.LookupEnv", "os.getenv", "default=8080", "workflow", "dotenv", "terraform"} {
		if !strings.Contains(portText, want) {
			t.Fatalf("PORT missing %q\n%s", want, portText)
		}
	}
	if port.Entries[0].Total < 5 {
		t.Fatal(portText)
	}

	region, regionText := runConfig(t, ctx, store, ConfigRequest{Target: "AWS_REGION"})
	if region.Entries[0].Total < 1 || !strings.Contains(regionText, "terragrunt") || !strings.Contains(regionText, "default=us-east-1") {
		t.Fatal(regionText)
	}
	image, imageText := runConfig(t, ctx, store, ConfigRequest{Target: "image_tag"})
	if image.Entries[0].Total != 1 || !strings.Contains(imageText, "TF_VAR_image_tag") || !strings.Contains(imageText, "default=v1") {
		t.Fatal(imageText)
	}

	none, noneText := runConfig(t, ctx, store, ConfigRequest{Target: "COMMENTED_OUT"})
	if none.Entries[0].Total != 0 || !strings.Contains(noneText, "no definitions or reads") {
		t.Fatal(noneText)
	}

	multi, multiText := runConfig(t, ctx, store, ConfigRequest{Names: []string{"customer_id", "PORT"}})
	if len(multi.Entries) != 2 || !strings.Contains(multiText, "config customer_id:") || !strings.Contains(multiText, "config PORT:") {
		t.Fatal(multiText)
	}

	filtered, filteredText := runConfig(t, ctx, store, ConfigRequest{Target: "customer_id", In: "deploy"})
	if filtered.Entries[0].Total == 0 {
		t.Fatal(filteredText)
	}
	for _, h := range filtered.Entries[0].Hits {
		if !strings.HasPrefix(h.FilePath, "deploy/") {
			t.Fatalf("outside --in: %+v\n%s", h, filteredText)
		}
	}
}

func TestConfigBudgetLimitJSONAndIndex(t *testing.T) {
	root := t.TempDir()
	var lines strings.Builder
	for i := 0; i < 30; i++ {
		lines.WriteString("KEY_")
		if i < 10 {
			lines.WriteString("0")
		}
		lines.WriteString(itoa(i))
		lines.WriteString("=v\n")
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte(lines.String()), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := WithView(context.Background(), []string{root}, "")
	store := memstore.New()
	_, text := runConfig(t, ctx, store, ConfigRequest{Target: "key", Budget: 80})
	if !strings.Contains(text, "more:") || !strings.Contains(text, "--budget") || !strings.Contains(text, "--limit") {
		t.Fatalf("budget did not keep a remainder line\n%s", text)
	}
	if !strings.Contains(text, ".env") {
		t.Fatal(text)
	}

	limited, _ := runConfig(t, ctx, store, ConfigRequest{Target: "key", Limit: 2})
	if limited.Entries[0].Omitted == 0 || len(limited.Entries[0].Hits) != 2 || len(limited.Entries[0].Files) < 1 {
		t.Fatalf("%+v", limited.Entries[0])
	}

	id := "0123456789abcdef01234567"
	if err := store.AddNode(ctx, &graph.Node{
		ID: id, Type: graph.NodeDependency, Name: "INDEX_ONLY", FilePath: "indexed.go", Line: 4,
		Properties: map[string]string{"kind": "env_read", "via": "os.Getenv"},
	}); err != nil {
		t.Fatal(err)
	}
	indexed, indexedText := runConfig(t, WithView(context.Background(), nil, ""), store, ConfigRequest{Target: "INDEX_ONLY"})
	if indexed.Entries[0].Total != 1 || !strings.Contains(indexedText, "indexed.go:4") || strings.Contains(indexedText, id) {
		t.Fatal(indexedText)
	}

	if err := store.AddNode(ctx, &graph.Node{
		ID: "same", Type: graph.NodeVariable, Name: "KEY_00", FilePath: ".env", Line: 1,
		Properties: map[string]string{"kind": "env_def", "via": "dotenv", "default": "v"},
	}); err != nil {
		t.Fatal(err)
	}
	once, _ := runConfig(t, ctx, store, ConfigRequest{Target: "KEY_00"})
	n := 0
	for _, h := range once.Entries[0].Hits {
		if h.Name == "KEY_00" && h.FilePath == ".env" && h.Line == 1 && h.Via == "dotenv" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("dedupe = %d %+v", n, once.Entries[0].Hits)
	}

	raw := configJSON(t, ctx, store, "KEY_00")
	var parsed ConfigResult
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Method != "config" || parsed.Entries[0].Hits[0].Kind != "env_def" || parsed.Entries[0].Hits[0].Default != "v" {
		t.Fatalf("%s", raw)
	}
	if strings.Contains(string(raw), `"id":`) {
		t.Fatal(string(raw))
	}
}

func TestConfigCommandAndTool(t *testing.T) {
	ctx, store, _ := configRepo(t)
	dispatch := func(c context.Context, op string, payload json.RawMessage) (json.RawMessage, error) {
		v, ok := Lookup(op)
		if !ok {
			t.Fatal(op)
		}
		return v.Handle(c, store, payload)
	}
	var out bytes.Buffer
	found := false
	for _, c := range Commands(dispatch) {
		if c.Name() != "config" {
			continue
		}
		found = true
		c.SetOut(&out)
		c.SetArgs([]string{"customer_id"})
		if err := c.ExecuteContext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if !found || !strings.Contains(out.String(), "definitions:") || !strings.Contains(out.String(), "CUSTOMER_ID") {
		t.Fatalf("cli:\n%s", out.String())
	}
	for _, tool := range Tools(dispatch) {
		if tool.Name() != "config" {
			continue
		}
		text, ok := tool.Execute(ctx, map[string]any{"target": "PORT", "json": true})
		if !ok || !json.Valid([]byte(text)) || !strings.Contains(text, `"kind"`) {
			t.Fatalf("mcp ok=%v\n%s", ok, text)
		}
		if _, bad := tool.Execute(ctx, map[string]any{}); bad {
			t.Fatal("accepted empty args")
		}
		return
	}
	t.Fatal("config missing from Tools")
}

func configRepo(t *testing.T) (context.Context, graph.Store, string) {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"api/main.go":                      goEnvSrc,
		"api/settings.py":                  pyEnvSrc,
		"web/env.ts":                       tsEnvSrc,
		"deploy/compose.yaml":              composeEnvSrc,
		"deploy/app.yaml":                  k8sEnvSrc,
		"charts/api/templates/deploy.yaml": helmEnvSrc,
		".github/workflows/ci.yml":         workflowEnvSrc,
		".env":                             dotenvSrc,
		"infra/main.tf":                    tfEnvSrc,
		"infra/terragrunt.hcl":             tgEnvSrc,
		"infra/terraform.tfvars":           tfvarsSrc,
	}
	for rel, body := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return WithView(context.Background(), []string{root}, ""), memstore.New(), root
}

func runConfig(t *testing.T, ctx context.Context, store graph.Store, r ConfigRequest) (ConfigResult, string) {
	t.Helper()
	v, ok := Lookup("config")
	if !ok {
		t.Fatal("missing config")
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	data, err := v.Handle(ctx, store, b)
	if err != nil {
		t.Fatal(err)
	}
	var result ConfigResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := renderConfig(&out, data, r); err != nil {
		t.Fatal(err)
	}
	return result, out.String()
}

func configJSON(t *testing.T, ctx context.Context, store graph.Store, target string) []byte {
	t.Helper()
	v, _ := Lookup("config")
	b, _ := json.Marshal(ConfigRequest{Target: target, JSON: true})
	data, err := v.Handle(ctx, store, b)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := renderConfig(&out, data, ConfigRequest{JSON: true}); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func assertHit(t *testing.T, nodes []*graph.Node, kind, name, via, def string) {
	t.Helper()
	for _, n := range nodes {
		if n == nil || n.Properties["kind"] != kind || n.Name != name || n.Properties["via"] != via {
			continue
		}
		if n.Properties["default"] != def {
			continue
		}
		if kind == "env_read" && n.Type != graph.NodeDependency {
			t.Fatalf("%s %s type %s", kind, name, n.Type)
		}
		if kind == "env_def" && n.Type != graph.NodeVariable {
			t.Fatalf("%s %s type %s", kind, name, n.Type)
		}
		if n.Line < 1 {
			t.Fatalf("line %+v", n)
		}
		return
	}
	t.Fatalf("missing %s %s via %s default %q in %s", kind, name, via, def, summarize(nodes))
}

func assertAbsent(t *testing.T, nodes []*graph.Node, name string) {
	t.Helper()
	for _, n := range nodes {
		if n != nil && n.Name == name {
			t.Fatalf("unexpected %s", name)
		}
	}
}

func summarize(nodes []*graph.Node) string {
	var b strings.Builder
	for _, n := range nodes {
		if n == nil {
			continue
		}
		b.WriteString(n.Properties["kind"])
		b.WriteByte(' ')
		b.WriteString(n.Name)
		b.WriteByte(' ')
		b.WriteString(n.Properties["via"])
		b.WriteByte(' ')
		b.WriteString(n.Properties["default"])
		b.WriteByte('\n')
	}
	return b.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
