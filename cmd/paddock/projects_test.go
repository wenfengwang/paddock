// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const twoProjects = `{"data":[{"id":"prj_a","name":"Alpha","createdAt":"2026-11-19T08:15:00.000Z"},` +
	`{"id":"prj_b","name":"Beta","createdAt":"2026-11-19T08:16:00.000Z"}],"nextCursor":null}`

func projectsFake(t *testing.T, creds string) (*fake, string) {
	t.Helper()
	f := newFake(t)
	f.on("GET /v1/projects", 200, twoProjects)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	t.Setenv("PADDOCK_PROJECT", "")
	path := writeCLICredentials(t, strings.ReplaceAll(creds, "BASE", f.base()))
	return f, path
}

func TestProjectsList(t *testing.T) {
	f, _ := projectsFake(t, `{"credential":"cred_file","baseUrl":"BASE","project":"prj_b"}`)
	r := run(t, "projects", "list")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 3 || !strings.Contains(lines[0], "PROJECT") || strings.Fields(lines[1])[0] != "prj_a" ||
		strings.Join(strings.Fields(lines[2])[:3], " ") != "* prj_b Beta" {
		t.Fatalf("list: %+v", r)
	}
	if got := f.requests(); len(got) != 1 || got[0].auth != "Bearer cred_file" {
		t.Fatalf("requests %+v", got)
	}
	r = run(t, "projects", "list", "--json")
	var list []map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &list) != nil || len(list) != 2 || list[0]["id"] != "prj_a" ||
		list[0]["default"] != false || list[1]["default"] != true || list[1]["name"] != "Beta" {
		t.Fatalf("list json: %+v", r)
	}

	t.Setenv("PADDOCK_PROJECT", "prj_a")
	if r := run(t, "projects", "list"); r.code != 0 || strings.Count(r.stdout, "*") != 1 || !strings.Contains(r.stdout, "*  prj_b") {
		t.Fatalf("PADDOCK_PROJECT does not move the mark off the file's default: %+v", r)
	}

	f.on("GET /v1/projects", 200, `{"data":[],"nextCursor":null}`)
	if r := run(t, "projects", "list"); r.code != 0 || r.stdout != "No projects.\n" {
		t.Fatalf("empty: %+v", r)
	}
}

func TestProjectsUse(t *testing.T) {
	f, path := projectsFake(t, `{"credential":"cred_file","baseUrl":"BASE"}`)
	r := run(t, "projects", "use", "prj_b")
	if r.code != 0 || r.stdout != "Default project: prj_b (Beta), saved to "+path+".\n" {
		t.Fatalf("use: %+v", r)
	}
	var creds map[string]string
	data, _ := os.ReadFile(path)
	if json.Unmarshal(data, &creds) != nil || creds["project"] != "prj_b" || creds["credential"] != "cred_file" || creds["baseUrl"] != f.base() {
		t.Fatalf("credentials = %s", data)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials mode = %v", info.Mode().Perm())
	}
	f.on("GET /v1/projects/prj_b/agents", 200, `{"data":[],"nextCursor":null}`)
	if r := run(t, "agents", "list"); r.code != 0 {
		t.Fatalf("agents list in the default: %+v", r)
	}

	n := len(f.requests())
	r = run(t, "projects", "use", "prj_zzz")
	if r.code != 1 || !strings.Contains(r.stderr, "the credential does not reach the project prj_zzz, so the default is unchanged") {
		t.Fatalf("unknown project: %+v", r)
	}
	if after, _ := os.ReadFile(path); string(after) != string(data) {
		t.Fatalf("an unknown project changed the credentials: %s", after)
	}
	if got := f.requests(); len(got) != n+1 || got[n].path != "/v1/projects" {
		t.Fatalf("requests %+v", got[n:])
	}

	t.Setenv("PADDOCK_CREDENTIAL", "cred_env")
	if r := run(t, "projects", "use", "prj_a"); r.code != 1 || !strings.Contains(r.stderr, "PADDOCK_CREDENTIAL is set") {
		t.Fatalf("env key: %+v", r)
	}
	if after, _ := os.ReadFile(path); string(after) != string(data) {
		t.Fatalf("an env key changed the credentials: %s", after)
	}
	if r := run(t, "projects", "use"); r.code != 2 {
		t.Fatalf("no project: %+v", r)
	}
}

func TestAuthLoginWithSeveralProjects(t *testing.T) {
	f := deviceFake(t, "ok")
	f.on("GET /v1/projects", 200, twoProjects)
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", f.base())
	t.Setenv("PADDOCK_PROJECT", "")
	path := filepath.Join(dir, "paddock", "client", "credentials")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"credential":"cred_old","baseUrl":"`+f.base()+`","project":"prj_old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := run(t, "auth", "login")
	if r.code != 0 || !strings.Contains(r.stdout, "The credential reaches 2 projects, so no default project is set; choose one with paddock projects use PROJECT:\n") ||
		!strings.Contains(r.stdout, "prj_a") || !strings.Contains(r.stdout, "Beta") {
		t.Fatalf("login: %+v", r)
	}
	var creds map[string]string
	data, _ := os.ReadFile(path)
	if json.Unmarshal(data, &creds) != nil || creds["credential"] == "" || creds["credential"] == "cred_old" || creds["project"] != "" {
		t.Fatalf("login keeps the earlier default: %s", data)
	}

	f.on("GET /v1/projects", 200, `{"data":[],"nextCursor":null}`)
	if r := run(t, "auth", "login"); r.code != 0 || !strings.Contains(r.stdout, "The credential reaches no project, so no default project is set.\n") {
		t.Fatalf("login with no project: %+v", r)
	}
}

func TestAWriteRetriedAfterA5xxKeepsItsIdempotencyKey(t *testing.T) {
	f, _ := projectsFake(t, `{"credential":"cred_file","baseUrl":"BASE","project":"prj_b"}`)
	calls := 0
	f.handle("POST /v1/projects", func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			w.WriteHeader(500)
			fmt.Fprint(w, `{"error":{"code":"internal","message":"m","retryable":true,"details":{}}}`)
			return
		}
		fmt.Fprint(w, `{"id":"prj_c","name":"Gamma","createdAt":"2026-11-19T08:17:00.000Z"}`)
	})
	if r := run(t, "projects", "create", "Gamma", "--json"); r.code != 0 {
		t.Fatalf("create: %+v", r)
	}
	got := f.requests()
	if len(got) != 2 || got[0].idempotencyKey == "" || got[0].idempotencyKey != got[1].idempotencyKey {
		t.Fatalf("requests %+v", got)
	}
}
