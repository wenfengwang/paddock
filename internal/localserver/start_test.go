// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/wenfengwang/paddock/internal/platform/pgembed"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/local"
)

func cachedPostgres(t *testing.T) pgembed.Release {
	t.Helper()
	pgtest.URL(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	arch := map[string]string{"arm64": "arm64v8", "amd64": "amd64"}[runtime.GOARCH]
	matches, _ := filepath.Glob(filepath.Join(home, ".embedded-postgres-go", "embedded-postgres-binaries-"+runtime.GOOS+"-"+arch+"-*.txz"))
	if len(matches) == 0 {
		t.Skip("no cached PostgreSQL binaries")
	}
	txz, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	var jar bytes.Buffer
	zw := zip.NewWriter(&jar)
	w, _ := zw.Create("postgres.txz")
	w.Write(txz)
	zw.Close()
	maven := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(jar.Bytes()) }))
	t.Cleanup(maven.Close)
	return pgembed.Release{Version: pgembed.Pinned.Version, Archives: map[string]pgembed.Archive{
		runtime.GOOS + "/" + runtime.GOARCH: {URL: maven.URL, SHA256: fmt.Sprintf("%x", sha256.Sum256(jar.Bytes()))},
	}}
}

func buildPaddock(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "paddock")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/paddock")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func get(t *testing.T, url, key string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func editFile(t *testing.T, path string, edit func(testFile)) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	edit(testFile(m))
	testFile(m).write(t, filepath.Dir(path))
}

func TestStartStopStatus(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the CLI and runs a server")
	}
	t.Parallel()
	oldNode, bin := t.TempDir(), filepath.Join(t.TempDir(), "paddock")
	writeScript(t, filepath.Join(oldNode, "node"), "echo v20.1.0\n")
	vars := map[string]string{"PATH": oldNode + ":/usr/bin:/bin", "PADDOCK_DAEMON_BIN": ""}
	getenv := func(name string) string {
		if v, ok := vars[name]; ok {
			return v
		}
		return os.Getenv(name)
	}
	writeScript(t, bin, fmt.Sprintf("exec env PATH=%s PADDOCK_DAEMON_BIN= %s \"$@\"\n", vars["PATH"], buildPaddock(t)))
	release := cachedPostgres(t)
	homeDir, err := os.MkdirTemp("/tmp", "pdk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(homeDir) })
	ctx := context.Background()

	saved := map[string]string{}
	opts := StartOptions{
		Home: homeDir, Getenv: getenv, Executable: bin, Postgres: &release, CredentialsFile: "/creds",
		SaveCredentials: func(key, project, base string) error {
			saved["key"], saved["project"], saved["base"] = key, project, base
			return nil
		},
	}
	path := filepath.Join(homeDir, "paddock-server.yaml")
	if _, err := EnsureConfig(path); err != nil {
		t.Fatal(err)
	}
	httpPort, grpcPort, pgPort := porttest.Port(t), porttest.Port(t), porttest.Port(t)
	t.Cleanup(func() { _ = Stop(ctx, homeDir, getenv) })
	editFile(t, path, func(f testFile) {
		f.section("deployment")["public_url"] = fmt.Sprintf("http://127.0.0.1:%d", httpPort)
		f.section("database")["embedded"].(map[string]any)["port"] = pgPort
		f.section("server")["listen"] = map[string]any{"http": fmt.Sprintf("127.0.0.1:%d", httpPort), "grpc": fmt.Sprintf("127.0.0.1:%d", grpcPort)}
		f.section("models")["public_url"] = fmt.Sprintf("http://127.0.0.1:%d/models", httpPort)
	})
	_, err = Start(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), "paddock server run failed: local sandbox provider: ") || !strings.Contains(err.Error(), "paddockd not found") {
		t.Fatalf("Start without paddockd = %v", err)
	}

	releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/paddockd/0.0.1-test/paddockd" {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(releases.Close)
	editFile(t, path, func(f testFile) {
		f.section("gateway")["public_addr"] = "gateway.example.com:443"
		f.section("gateway")["daemon_release_version"] = "0.0.1-test"
		f["runtime"] = map[string]any{"daemon_releases_url": releases.URL + "/paddockd"}
		f["sandbox"] = map[string]any{"providers": []any{map[string]any{"name": "e2b", "kind": "e2b", "default": true, "api_key": "e2b-key", "domain": "e2b.invalid", "image": "tpl"}}}
	})
	_, err = Start(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), "sandbox.providers[0]: models.public_url") {
		t.Fatalf("Start with an e2b instance and a loopback model endpoint = %v", err)
	}
	editFile(t, path, func(f testFile) { f.section("models")["public_url"] = "https://models.example.com/models" })
	file := loadTestFile(t, path)
	key := file.Keys.DeploymentSecret.Value()
	res, err := Start(ctx, opts)
	if err != nil {
		b, _ := os.ReadFile(filepath.Join(homeDir, "logs", "server.log"))
		t.Fatalf("Start: %v\n%s", err, b)
	}
	if _, err := os.Stat(Home{Dir: homeDir}.ErrorFile()); !os.IsNotExist(err) {
		t.Fatal("a healthy run left the error of the failed one")
	}
	b, err := os.ReadFile(Home{Dir: homeDir}.LocalProjectFile())
	project := strings.TrimSpace(string(b))
	if err != nil || !strings.HasPrefix(project, "prj_") {
		t.Fatalf("local project %q, %v", project, err)
	}
	if res.AlreadyRunning || res.NewSecret != "" || res.BaseURL != fmt.Sprintf("http://127.0.0.1:%d", httpPort) || res.Sandbox != "e2b" ||
		saved["key"] != key || saved["project"] != project || saved["base"] != res.BaseURL || res.CredentialsFile != "/creds" || res.ConfigFile != path {
		t.Fatalf("result %+v, saved %v", res, saved)
	}
	joined := strings.Join(res.Warnings, "\n")
	for _, want := range []string{"Node 22", "paddockd", "models.providers in " + path} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings lack %q: %q", want, res.Warnings)
		}
	}
	for k, want := range map[string]int{"": http.StatusUnauthorized, "wrong": http.StatusUnauthorized, key: http.StatusOK} {
		if status := get(t, res.BaseURL+"/v1/projects/"+project+"/agents?limit=1", k); status != want {
			t.Errorf("GET /projects/%s/agents with key %q = %d, want %d", project, k, status, want)
		}
	}
	if !strings.Contains(res.Postgres, "127.0.0.1:"+strconv.Itoa(pgPort)) {
		t.Errorf("postgres line %q", res.Postgres)
	}
	st, err := GetStatus(homeDir, "")
	if err != nil || !st.Running || !st.Postgres || st.BaseURL != res.BaseURL || st.PID == 0 || st.ConfigChanged ||
		!strings.Contains(strings.Join(st.Warnings, "\n"), "models.providers in "+path) {
		t.Fatalf("status %+v, %v", st, err)
	}

	editFile(t, path, func(f testFile) { f.section("deployment")["log_level"] = "debug" })
	again, err := Start(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !again.AlreadyRunning || !again.ConfigChanged || saved["key"] != key {
		t.Fatalf("second start %+v, saved %v", again, saved)
	}
	if st, err := GetStatus(homeDir, ""); err != nil || !st.ConfigChanged {
		t.Fatalf("status after a change %+v, %v", st, err)
	}

	if err := Stop(ctx, homeDir, getenv); err != nil {
		t.Fatal(err)
	}
	saved = map[string]string{}
	restarted, err := Start(ctx, opts)
	if err != nil {
		b, _ := os.ReadFile(filepath.Join(homeDir, "logs", "server.log"))
		t.Fatalf("restart: %v\n%s", err, b)
	}
	if restarted.AlreadyRunning || restarted.ConfigChanged || saved["key"] != key {
		t.Fatalf("restart %+v, saved %v", restarted, saved)
	}
	sockets := local.SocketDir(getenv)
	if err := local.EnsureSocketDir(sockets); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(local.AgentsDir(homeDir), "agt_stale"), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := local.SocketPath(sockets, homeDir, "agt_stale", local.RolePlatform)
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Stop(ctx, homeDir, getenv); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stop left a stale socket: %v", err)
	}
	st, err = GetStatus(homeDir, "")
	if err != nil || st.Running || st.Postgres {
		t.Fatalf("status after stop %+v, %v", st, err)
	}
	if err := Stop(ctx, homeDir, getenv); err != ErrNotRunning {
		t.Fatalf("second stop = %v", err)
	}
}

func TestHealthyRequiresTheServersNonce(t *testing.T) {
	answer := "mine"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"service":"paddock","status":"ok","nonce":%q}`, answer)
	}))
	defer srv.Close()
	ctx := context.Background()
	h := Home{Dir: t.TempDir()}
	lock, err := h.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if ok, err := h.healthy(ctx, srv.URL); ok || err != nil {
		t.Fatalf("before run/server.json holds a nonce: %v, %v", ok, err)
	}
	if err := h.write(state{Nonce: "mine"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.healthy(ctx, srv.URL); !ok || err != nil {
		t.Fatalf("the server's own nonce: %v, %v", ok, err)
	}
	answer = "another"
	if ok, err := h.healthy(ctx, srv.URL); ok || err == nil || !strings.Contains(err.Error(), "another process answers on "+srv.URL) {
		t.Fatalf("another process's nonce: %v, %v", ok, err)
	}
}
