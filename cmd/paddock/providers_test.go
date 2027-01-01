// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const modelProviderJSON = `{"name":"acme","protocols":["openai","anthropic"],"baseUrl":"https://llm.acme.dev","keyPreview":"sk-a…wxyz",` +
	`"models":[{"id":"m-large"},{"id":"m-small"}],"status":"ok","lastError":null,"statusChangedAt":"2026-12-01T08:00:00Z",` +
	`"createdAt":"2026-12-01T08:00:00Z","updatedAt":"2026-12-01T08:00:00Z"}`

const deploymentSandboxJSON = `{"id":"main","name":"main","kind":"e2b","scope":"deployment","default":true,` +
	`"config":{"domain":"e2b.app","image":"base","idleSleepSeconds":600},"createdAt":null,"orphans":[]}`

const sandboxProviderJSON = `{"id":"sbp_01","name":"e2b","kind":"e2b","scope":"project","default":false,` +
	`"config":{"domain":"e2b.app","image":"base","idleSleepSeconds":900},"createdAt":"2026-12-01T08:00:00Z",` +
	`"orphans":[{"agentId":"agt_1","lastError":"list sandboxes: unreachable"},{"agentId":"agt_2","lastError":null}]}`

func reqBody(t *testing.T, r recorded) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.body), &m); err != nil {
		t.Fatalf("body %q: %v", r.body, err)
	}
	return m
}

func TestModelProvidersCreate(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("POST /v1/projects/prj_test/model-providers", 200, modelProviderJSON)
	t.Setenv("ACME_KEY", "sk-acme-secret")

	r := run(t, "model-providers", "create", "acme", "--protocols", "openai, anthropic", "--models", "m-large, m-small",
		"--base-url", "https://llm.acme.dev", "--api-key-env", "ACME_KEY")
	if r.code != 0 || !strings.Contains(r.stdout, "m-large,m-small") || !strings.Contains(r.stdout, "sk-a…wxyz") || strings.Contains(r.stdout, "sk-acme-secret") {
		t.Fatalf("create: %+v", r)
	}
	got := reqBody(t, f.requests()[0])
	if got["name"] != "acme" || fmt.Sprint(got["protocols"]) != "[openai anthropic]" || got["apiKey"] != "sk-acme-secret" || got["baseUrl"] != "https://llm.acme.dev" ||
		got["testModel"] != nil || len(got["models"].([]any)) != 2 || got["models"].([]any)[1] != "m-small" {
		t.Fatalf("body %v", got)
	}

	r = runWith(t, runOpts{stdin: "sk-from-stdin\n"}, "model-providers", "create", "acme", "--protocols", "anthropic", "--models", "m", "--api-key-stdin", "--test-model", "m", "--json")
	if got := reqBody(t, f.requests()[1]); r.code != 0 || got["apiKey"] != "sk-from-stdin" || got["testModel"] != "m" || got["baseUrl"] != nil {
		t.Fatalf("stdin: %+v %v", r, got)
	}
	var printed map[string]any
	if json.Unmarshal([]byte(r.stdout), &printed) != nil || printed["name"] != "acme" {
		t.Fatalf("json: %q", r.stdout)
	}

	n := len(f.requests())
	for _, c := range []struct {
		opts runOpts
		args []string
		code int
		want string
	}{
		{args: []string{"--protocols", "anthropic", "--models", "m"}, code: 2, want: "--api-key-env VAR or --api-key-stdin"},
		{args: []string{"--protocols", "anthropic", "--models", "m", "--api-key-env", "ACME_KEY", "--api-key-stdin"}, code: 2, want: "one of --api-key-env and --api-key-stdin"},
		{args: []string{"--models", "m", "--api-key-env", "ACME_KEY"}, code: 2, want: "--protocols and --models are required"},
		{args: []string{"--protocols", "anthropic", "--models", " , ", "--api-key-env", "ACME_KEY"}, code: 2, want: "--protocols and --models are required"},
		{args: []string{"--protocols", "anthropic", "--models", "m", "--api-key-env", "NO_SUCH_KEY"}, code: 1, want: "NO_SUCH_KEY, which --api-key-env names, is empty or unset"},
		{opts: runOpts{terminal: true}, args: []string{"--protocols", "anthropic", "--models", "m", "--api-key-stdin"}, code: 2, want: "standard input, which is a terminal"},
	} {
		r := runWith(t, c.opts, append([]string{"model-providers", "create", "acme"}, c.args...)...)
		if r.code != c.code || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%v: %+v", c.args, r)
		}
	}
	if len(f.requests()) != n {
		t.Fatalf("a refused create reached the server: %+v", f.requests()[n:])
	}
}

func TestModelProvidersUpdate(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("PATCH /v1/projects/prj_test/model-providers/acme", 200, modelProviderJSON)

	if r := run(t, "model-providers", "update", "acme", "--models", "m-large,m-small"); r.code != 0 {
		t.Fatalf("update: %+v", r)
	}
	if got := f.requests()[0].body; got != `{"models":["m-large","m-small"]}` {
		t.Fatalf("models only: %s", got)
	}
	t.Setenv("ACME_KEY", "sk-new")
	if r := run(t, "model-providers", "update", "acme", "--api-key-env", "ACME_KEY", "--base-url", "https://llm2.acme.dev"); r.code != 0 {
		t.Fatalf("update key: %+v", r)
	}
	if got := f.requests()[1].body; got != `{"baseUrl":"https://llm2.acme.dev","apiKey":"sk-new"}` {
		t.Fatalf("key and base URL: %s", got)
	}
	if r := run(t, "model-providers", "update", "acme"); r.code != 2 || !strings.Contains(r.stderr, "nothing to change") {
		t.Fatalf("no flags: %+v", r)
	}
	if r := run(t, "model-providers", "update", "acme", "--protocols", "openai,anthropic"); r.code != 0 {
		t.Fatalf("protocols: %+v", r)
	}
	if got := f.requests()[2].body; got != `{"protocols":["openai","anthropic"]}` {
		t.Fatalf("protocols: %s", got)
	}
	if len(f.requests()) != 3 {
		t.Fatalf("requests %+v", f.requests())
	}
}

func TestModelProvidersListGetDelete(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("GET /v1/projects/prj_other/model-providers", 200, `{"data":[`+modelProviderJSON+`],"nextCursor":null}`)
	f.on("GET /v1/projects/prj_test/model-providers", 200, `{"data":[],"nextCursor":null}`)
	f.on("GET /v1/projects/prj_test/model-providers/acme", 200, modelProviderJSON)
	f.on("DELETE /v1/projects/prj_test/model-providers/acme", 204, "")

	r := run(t, "model-providers", "list", "--project", "prj_other")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 2 || strings.Join(strings.Fields(lines[0]), " ") != "NAME PROTOCOLS MODELS STATUS CREATED" ||
		strings.Join(strings.Fields(lines[1])[:4], " ") != "acme openai,anthropic m-large,m-small ok" {
		t.Fatalf("list: %+v", r)
	}
	if r := run(t, "model-providers", "list"); r.code != 0 || r.stdout != "No model providers.\n" {
		t.Fatalf("empty: %+v", r)
	}
	if r := run(t, "model-providers", "list", "--json"); r.code != 0 || strings.TrimSpace(r.stdout) != "[]" {
		t.Fatalf("empty json: %+v", r)
	}
	if r := run(t, "model-providers", "get", "acme"); r.code != 0 || !strings.Contains(r.stdout, "base url:") || !strings.Contains(r.stdout, "https://llm.acme.dev") {
		t.Fatalf("get: %+v", r)
	}
	if r := run(t, "model-providers", "delete", "acme"); r.code != 0 || r.stdout != "deleted acme\n" {
		t.Fatalf("delete: %+v", r)
	}
}

func TestSandboxProvidersCreate(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("POST /v1/projects/prj_test/sandbox-providers", 200, sandboxProviderJSON)
	file := filepath.Join(t.TempDir(), "e2b.json")
	if err := os.WriteFile(file, []byte(`{"apiKey":"e2b_secret","image":"base","idleSleepSeconds":60}`), 0o600); err != nil {
		t.Fatal(err)
	}

	r := run(t, "sandbox-providers", "create", "--kind", "e2b", "--config", "@"+file, "--idle-sleep", "900")
	if r.code != 0 || !strings.Contains(r.stdout, "sbp_01") || !strings.Contains(r.stdout, `{"domain":"e2b.app","image":"base","idleSleepSeconds":900}`) {
		t.Fatalf("create: %+v", r)
	}
	if got := f.requests()[0].body; got != `{"name":"e2b","kind":"e2b","config":{"apiKey":"e2b_secret","idleSleepSeconds":900,"image":"base"}}` {
		t.Fatalf("body %s", got)
	}
	if r := run(t, "sandbox-providers", "create", "--kind", "ssh", "--name", "build-box", "--config", `{"host":"10.0.0.5"}`); r.code != 0 {
		t.Fatalf("inline: %+v", r)
	}
	if got := f.requests()[1].body; got != `{"name":"build-box","kind":"ssh","config":{"host":"10.0.0.5"}}` {
		t.Fatalf("body %s", got)
	}

	n := len(f.requests())
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--kind", "e2b"}, "--kind and --config are required"},
		{[]string{"--config", "{}"}, "--kind and --config are required"},
		{[]string{"--kind", "e2b", "--config", "[1]"}, "want a JSON object"},
		{[]string{"--kind", "e2b", "--config", "{}", "--idle-sleep", "soon"}, `--idle-sleep "soon": want seconds`},
	} {
		if r := run(t, append([]string{"sandbox-providers", "create"}, c.args...)...); r.code != 2 || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%v: %+v", c.args, r)
		}
	}
	if r := run(t, "sandbox-providers", "create", "--kind", "e2b", "--config", "@"+filepath.Join(t.TempDir(), "missing.json")); r.code != 1 {
		t.Errorf("missing file: %+v", r)
	}
	if len(f.requests()) != n {
		t.Fatalf("a refused create reached the server: %+v", f.requests()[n:])
	}
}

func TestSandboxProvidersUpdate(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("GET /v1/projects/prj_other/sandbox-providers/sbp_01", 200, sandboxProviderJSON)
	f.on("PATCH /v1/projects/prj_other/sandbox-providers/sbp_01", 200, sandboxProviderJSON)

	if r := run(t, "sandbox-providers", "update", "sbp_01", "--idle-sleep", "300", "--project", "prj_other"); r.code != 0 {
		t.Fatalf("update: %+v", r)
	}
	reqs := f.requests()
	if len(reqs) != 2 || reqs[0].method != "GET" || reqs[1].body != `{"kind":"e2b","config":{"idleSleepSeconds":300}}` {
		t.Fatalf("requests %+v", reqs)
	}
	if r := run(t, "sandbox-providers", "update", "sbp_01", "--name", "e2b-main", "--config", `{"image":"next"}`, "--project", "prj_other"); r.code != 0 {
		t.Fatalf("rename: %+v", r)
	}
	if got := f.requests()[3].body; got != `{"name":"e2b-main","kind":"e2b","config":{"image":"next"}}` {
		t.Fatalf("body %s", got)
	}
	if r := run(t, "sandbox-providers", "update", "sbp_01", "--idle-sleep", "none", "--project", "prj_other"); r.code != 0 {
		t.Fatalf("idle sleep none: %+v", r)
	}
	if got := f.requests()[5].body; got != `{"kind":"e2b","config":{"idleSleepSeconds":null}}` {
		t.Fatalf("body %s", got)
	}
	if r := run(t, "sandbox-providers", "update", "sbp_01", "--project", "prj_other"); r.code != 2 || !strings.Contains(r.stderr, "nothing to change") {
		t.Fatalf("no flags: %+v", r)
	}
	if r := run(t, "sandbox-providers", "update", "sbp_01", "--kind", "ssh"); r.code != 2 || !strings.Contains(r.stderr, "unknown flag --kind") {
		t.Fatalf("kind: %+v", r)
	}
	if len(f.requests()) != 6 {
		t.Fatalf("requests %+v", f.requests())
	}
}

func TestSandboxProvidersListGetDelete(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("GET /v1/projects/prj_test/sandbox-providers", 200, `{"data":[`+deploymentSandboxJSON+`,`+sandboxProviderJSON+`],"nextCursor":null}`)
	f.on("GET /v1/projects/prj_test/sandbox-providers/sbp_01", 200, sandboxProviderJSON)
	f.on("DELETE /v1/projects/prj_test/sandbox-providers/sbp_01", 204, "")

	r := run(t, "sandbox-providers", "list")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 3 || strings.Join(strings.Fields(lines[0]), " ") != "ID NAME KIND SCOPE CREATED" ||
		strings.Join(strings.Fields(lines[1]), " ") != "main main e2b deployment, read-only, default -" ||
		strings.Join(strings.Fields(lines[2])[:4], " ") != "sbp_01 e2b e2b project" {
		t.Fatalf("list: %+v", r)
	}
	var got map[string]any
	if r := run(t, "sandbox-providers", "get", "sbp_01", "--json"); r.code != 0 || json.Unmarshal([]byte(r.stdout), &got) != nil || got["id"] != "sbp_01" {
		t.Fatalf("get: %+v", r)
	}
	if r := run(t, "sandbox-providers", "get", "sbp_01"); r.code != 0 ||
		!strings.Contains(r.stdout, "agt_1 (last delete failed: list sandboxes: unreachable)") || !strings.Contains(r.stdout, "agt_2 (being deleted)") {
		t.Fatalf("get: %+v", r)
	}
	if r := run(t, "sandbox-providers", "delete", "sbp_01", "--json"); r.code != 0 || strings.TrimSpace(r.stdout) != "{\n  \"deleted\": \"sbp_01\"\n}" {
		t.Fatalf("delete: %+v", r)
	}
}
