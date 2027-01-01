// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/localserver"
	"github.com/wenfengwang/paddock/internal/platform/config"
)

func writeConfigFile(t *testing.T, xdg, rel, body string) string {
	t.Helper()
	path := filepath.Join(xdg, "paddock", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLocalUsesTheServerCredentials(t *testing.T) {
	cloud, local := newFake(t), newFake(t)
	cloud.on("GET /v1/projects/prj_cloud/agents", 200, `{"data":[],"nextCursor":null}`)
	local.on("GET /v1/projects/prj_local/agents", 200, `{"data":[],"nextCursor":null}`)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	t.Setenv("PADDOCK_PROJECT", "")
	writeConfigFile(t, xdg, "client/credentials", `{"credential":"cred_cloud","baseUrl":"`+cloud.base()+`","project":"prj_cloud"}`)
	serverPath := writeConfigFile(t, xdg, "server/credentials", `{"credential":"cred_local","baseUrl":"`+local.base()+`","project":"prj_local"}`)

	if r := run(t, "agents", "list"); r.code != 0 {
		t.Fatalf("agents list: %+v", r)
	}
	if r := run(t, "agents", "list", "--local"); r.code != 0 {
		t.Fatalf("agents list --local: %+v", r)
	}
	if got := cloud.requests(); len(got) != 1 || got[0].auth != "Bearer cred_cloud" {
		t.Fatalf("cloud requests = %+v", got)
	}
	if got := local.requests(); len(got) != 1 || got[0].auth != "Bearer cred_local" {
		t.Fatalf("local requests = %+v", got)
	}

	r := run(t, "auth", "status", "--local")
	if !strings.Contains(r.stdout, local.base()) || !strings.Contains(r.stdout, serverPath) || !strings.Contains(r.stdout, "Credential  ****") ||
		!strings.Contains(r.stdout, "Project     prj_local  (credentials file "+serverPath+")") {
		t.Fatalf("auth status --local: %+v", r)
	}
	if r := run(t, "auth", "logout"); r.code != 0 {
		t.Fatalf("logout: %+v", r)
	}
	if _, err := os.Stat(serverPath); err != nil {
		t.Fatalf("logout removed the server credentials: %v", err)
	}
}

func TestLocalWithoutAServer(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	r := run(t, "agents", "list", "--local")
	if r.code != 1 || !strings.Contains(r.stderr, filepath.Join("paddock", "server", "credentials")) || !strings.Contains(r.stderr, "paddock server start") {
		t.Fatalf("--local without server credentials: %+v", r)
	}
}

func TestLocalWithoutAServerKey(t *testing.T) {
	cloud := newFake(t)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	writeConfigFile(t, xdg, "client/credentials", `{"credential":"cred_cloud","baseUrl":"`+cloud.base()+`"}`)
	writeConfigFile(t, xdg, "server/credentials", `{"baseUrl":"`+cloud.base()+`"}`)
	r := run(t, "agents", "list", "--local")
	if r.code != 1 || !strings.Contains(r.stderr, "credential") || !strings.Contains(r.stderr, "paddock server start") {
		t.Fatalf("--local without a key: %+v", r)
	}
	if got := cloud.requests(); len(got) != 0 {
		t.Fatalf("requests = %+v", got)
	}
}

func TestLocalIsNotAFlagOfInitLoginOrServer(t *testing.T) {
	for _, args := range [][]string{{"init", "--local"}, {"auth", "login", "--local"}, {"auth", "logout", "--local"}, {"server", "status", "--local"},
		{"projects", "use", "prj_1", "--local"}} {
		if r := run(t, args...); r.code != 2 || !strings.Contains(r.stderr, "unknown flag --local") {
			t.Errorf("%v: %+v", args, r)
		}
	}
}

func TestTheOldCredentialsFileIsNotRead(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	writeConfigFile(t, xdg, "credentials", `{"credential":"cred_old","baseUrl":"http://old.test"}`)
	r := run(t, "auth", "status", "--json")
	var st map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &st) != nil || st["loggedIn"] != false {
		t.Fatalf("status with only the old file: %+v", r)
	}
	r = run(t, "auth", "status")
	if r.code != 0 || !strings.Contains(r.stdout, "Not logged in") {
		t.Fatalf("status text with only the old file: %+v", r)
	}
	t.Setenv("PADDOCK_CREDENTIAL", "cred_env")
	r = run(t, "auth", "status")
	if r.code != 1 || !strings.Contains(r.stderr, "PADDOCK_CREDENTIAL is set; also set PADDOCK_BASE_URL") {
		t.Fatalf("status with an env credential and no base URL: %+v", r)
	}
}

func TestServerStartWritesOnlyTheServerCredentials(t *testing.T) {
	home := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	client := `{"credential":"cred_cloud","baseUrl":"https://paddock.example.com"}`
	clientPath := writeConfigFile(t, xdg, "client/credentials", client)

	h := localserver.Home{Dir: home}
	if _, err := localserver.EnsureConfig(h.ConfigFile()); err != nil {
		t.Fatal(err)
	}
	file, err := config.Load(h.ConfigFile(), config.RoleServer)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(holdLock(t, h.LockFile()), "%d\n", os.Getpid())
	if err := os.WriteFile(h.LocalProjectFile(), []byte("prj_local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.StateFile(), []byte(`{"baseUrl":"http://127.0.0.1:18080"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	r := run(t, "server", "start", "--home", home, "--json")
	if r.code != 0 {
		t.Fatalf("server start: %+v", r)
	}
	serverPath := filepath.Join(xdg, "paddock", "server", "credentials")
	var res struct {
		CredentialsFile string `json:"credentialsFile"`
	}
	if json.Unmarshal([]byte(r.stdout), &res) != nil || res.CredentialsFile != serverPath {
		t.Fatalf("server start = %s", r.stdout)
	}
	data, err := os.ReadFile(serverPath)
	if err != nil || strings.TrimSpace(string(data)) != "{\n  \"credential\": \""+file.Keys.DeploymentSecret.Value()+"\",\n  \"baseUrl\": \"http://127.0.0.1:18080\",\n  \"project\": \"prj_local\"\n}" {
		t.Fatalf("server credentials = %s, %v", data, err)
	}
	if info, _ := os.Stat(serverPath); info.Mode().Perm() != 0o600 {
		t.Fatalf("server credentials mode = %v", info.Mode().Perm())
	}
	if data, _ := os.ReadFile(clientPath); string(data) != client {
		t.Fatalf("server start changed the client credentials: %s", data)
	}
}

func TestLocalIgnoresTheEnvKeyAndProject(t *testing.T) {
	cloud, local := newFake(t), newFake(t)
	cloud.on("GET /v1/projects/prj_cloud/agents", 200, `{"data":[],"nextCursor":null}`)
	local.on("GET /v1/projects/prj_local/agents", 200, `{"data":[],"nextCursor":null}`)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("PADDOCK_CREDENTIAL", "cred_cloud")
	t.Setenv("PADDOCK_BASE_URL", "")
	t.Setenv("PADDOCK_PROJECT", "prj_cloud")
	writeConfigFile(t, xdg, "server/credentials", `{"credential":"local-secret","baseUrl":"`+local.base()+`","project":"prj_local"}`)

	if r := run(t, "agents", "list", "--local"); r.code != 0 {
		t.Fatalf("agents list --local: %+v", r)
	}
	if got := cloud.requests(); len(got) != 0 {
		t.Fatalf("cloud requests = %+v", got)
	}
	if got := local.requests(); len(got) != 1 || got[0].auth != "Bearer local-secret" || got[0].path != "/v1/projects/prj_local/agents" {
		t.Fatalf("local requests = %+v", got)
	}
	if r := run(t, "agents", "list", "--local", "--project", "prj_other"); r.code != 1 || local.requests()[1].path != "/v1/projects/prj_other/agents" {
		t.Fatalf("--local --project: %+v", r)
	}

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if r := run(t, "agents", "list", "--local"); r.code != 1 || !strings.Contains(r.stderr, "paddock server start") {
		t.Fatalf("--local with only an env key: %+v", r)
	}
}

func TestLocalNeverReadsTheClientCredentials(t *testing.T) {
	local := newFake(t)
	local.on("GET /v1/projects/prj_local/agents", 200, `{"data":[],"nextCursor":null}`)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	t.Setenv("PADDOCK_PROJECT", "")
	writeConfigFile(t, xdg, "client/credentials", `not json`)
	writeConfigFile(t, xdg, "server/credentials", `{"credential":"cred_local","baseUrl":"`+local.base()+`","project":"prj_local"}`)

	if r := run(t, "agents", "list", "--local"); r.code != 0 {
		t.Fatalf("agents list --local: %+v", r)
	}
	if got := local.requests(); len(got) != 1 || got[0].auth != "Bearer cred_local" {
		t.Fatalf("local requests = %+v", got)
	}

	writeConfigFile(t, xdg, "client/credentials", `{"credential":"cred_cloud","baseUrl":"`+local.base()+`","project":"prj_cloud"}`)
	if r := run(t, "agents", "list", "--local"); r.code != 0 {
		t.Fatalf("agents list --local: %+v", r)
	}
	if got := local.requests(); len(got) != 2 || got[1].auth != "Bearer cred_local" || got[1].path != "/v1/projects/prj_local/agents" {
		t.Fatalf("local requests = %+v", got)
	}
}
