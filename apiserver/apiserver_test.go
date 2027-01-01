// SPDX-License-Identifier: AGPL-3.0-only

package apiserver_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"google.golang.org/grpc"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	gwservice "github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/host/hosttest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle/sandboxfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/providerfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	rtservice "github.com/wenfengwang/paddock/internal/runtimesvc/service"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func goTool() string { return "go" }

func buildDeployment(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	repo := filepath.Clean(filepath.Join(filepath.Dir(file), ".."))
	dir := t.TempDir()
	main, err := os.ReadFile(filepath.Join(repo, "apiserver", "testdata", "deployment", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(repo, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	mod := "module example.com/deployment\n\ngo " + strings.TrimPrefix(runtime.Version(), "go") + "\n\n" +
		"require github.com/wenfengwang/paddock v0.0.0\n\nreplace (\n\tgithub.com/wenfengwang/paddock => " + repo +
		"\n\tgo.paddockai.dev/agentsdk => " + filepath.Join(repo, "agentsdk") + "\n)\n"
	for name, b := range map[string][]byte{"main.go": main, "go.sum": sum, "go.mod": []byte(mod)} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "deployment")
	cmd := exec.Command(goTool(), "build", "-mod=mod", "-o", bin, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the deployment's api: %v\n%s", err, out)
	}
	return bin
}

func serveGRPC(t *testing.T, register func(grpc.ServiceRegistrar)) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	return lis.Addr().String()
}

func dial(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	cc, err := server.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}

type client struct {
	t   *testing.T
	key string
}

func (c client) do(method, url string, body any) (int, map[string]any) {
	c.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func TestADeploymentsOwnPlugin(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a module outside the repository")
	}
	bin := buildDeployment(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db := storetest.Open(t)

	credKey, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	credential, err := signedtoken.ParseKeys(credKey)
	if err != nil {
		t.Fatal(err)
	}
	apiHTTP, apiGRPC := porttest.Addr(t), porttest.Addr(t)
	api := svcv1.NewApiClient(dial(t, apiGRPC))
	rtLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rtLis.Close() })
	rtAddr := rtLis.Addr().String()
	gw, err := gwservice.New(ctx, gwservice.Deps{Pool: db.Pool, Api: api, Runtime: svcv1.NewRuntimeClient(dial(t, rtAddr)),
		RuntimeKeys: credential.Verifier, Log: log},
		gwservice.Config{PublicURL: "https://api.example.com", DaemonRelease: &linkv1.DaemonRelease{Version: "0.1.0", Url: "https://example.com/paddockd"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gw.Stop(context.Background()) })
	gwMux := http.NewServeMux()
	gwAddr := serveGRPC(t, func(g grpc.ServiceRegistrar) { gw.Register(&host.Servers{HTTP: gwMux, Internal: g, Daemon: g}) })
	f := e2bfake.New()
	t.Cleanup(f.Close)
	f.OnRun = func(_, _ string, argv []string) (sandbox.RunResult, bool) {
		if strings.Contains(argv[len(argv)-1], " supervise") {
			return sandbox.RunResult{Stdout: "supervisor started\nwake=0\n"}, true
		}
		return sandbox.RunResult{}, false
	}
	sandboxes := sandboxfake.New()
	t.Cleanup(sandboxes.Close)
	var vendorKey config.Secret
	vendorKey.UnmarshalText([]byte("e2b_deployment"))
	providers := rtservice.NewProvidersOn(providerfake.Daemons, rtservice.Network{Vendors: f.Client(), Releases: releasefake.Client()})
	rt, err := rtservice.New(ctx, rtservice.Deps{Pool: db.Pool, Providers: providers,
		Instances: []config.SandboxProvider{{Name: "e2b", Kind: config.SandboxE2B, Default: true, IdleSleepSeconds: 600, APIKey: vendorKey, Image: "paddock-claude-code"}},
		Gateway:   svcv1.NewSandboxesClient(dial(t, gwAddr)), Api: api, Keys: credential, Sandboxes: sandboxes, Log: log},
		rtservice.Config{Daemons: rtservice.Daemons{GatewayAddr: "gateway.example.com:443"}, Env: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Stop(context.Background()) })
	g := grpc.NewServer()
	rt.Register(&host.Servers{Internal: g})
	go g.Serve(rtLis)
	t.Cleanup(g.Stop)
	gwHTTP := httptest.NewServer(gwMux)
	t.Cleanup(gwHTTP.Close)

	tokenKey, _ := signedtoken.NewKey()
	project, other := ids.New("prj"), ids.New("prj")
	file := filepath.Join(t.TempDir(), "paddock-server.yaml")
	yaml := fmt.Sprintf("database:\n  url: %q\nkeys:\n  token: [%q]\n  encryption: %q\napi:\n  listen: { http: %q, grpc: %q }\ngateway:\n  internal_addr: %q\nruntime:\n  internal_addr: %q\n",
		db.URL, tokenKey, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)), apiHTTP, apiGRPC, gwAddr, rtAddr)
	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, bin, "--config", file)
	cmd.Env = append(os.Environ(), "DEPLOYMENT_PROJECT="+project, "DEPLOYMENT_CREDENTIAL=ci-credential-of-the-deployment")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
		if t.Failed() {
			t.Logf("the deployment's api:\n%s", stderr.String())
		}
	})
	base := "http://" + apiHTTP
	deadline := time.Now().Add(time.Minute)
	for {
		resp, err := http.Get(base + "/v1/projects")
		if err == nil {
			resp.Body.Close()
			break
		}
		select {
		case <-exited:
			t.Fatalf("the deployment's api exited:\n%s", stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the deployment's api does not listen: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	hosttest.CheckCORS(t, base+"/v1/projects")

	sqlDB := stdlib.OpenDBFromPool(db.Pool)
	t.Cleanup(func() { sqlDB.Close() })
	if _, err := sqlDB.ExecContext(ctx, `INSERT INTO api_projects (id, name, created_at) VALUES ($1, 'mine', now()), ($2, 'other', now())`, project, other); err != nil {
		t.Fatal(err)
	}
	if status, _ := (client{t: t, key: "another-credential"}).do("GET", base+"/v1/projects", nil); status != 401 {
		t.Fatalf("a credential the plugin refuses = %d, want 401", status)
	}
	if status, _ := (client{t: t, key: "another-credential"}).do("GET", gwHTTP.URL+"/v1/projects/"+ids.New("prj")+"/sessions", nil); status != 401 {
		t.Fatalf("a credential the plugin refuses at the gateway = %d, want 401", status)
	}
	c := client{t: t, key: "ci-credential-of-the-deployment"}
	status, out := c.do("GET", base+"/v1/projects", nil)
	var listed []string
	for _, p := range out["data"].([]any) {
		listed = append(listed, p.(map[string]any)["id"].(string))
	}
	want := []string{project, other}
	slices.Sort(listed)
	slices.Sort(want)
	if status != 200 || !slices.Equal(listed, want) {
		t.Fatalf("GET /projects = %d %v; the plugin reaches every project", status, out)
	}
	status, out = c.do("POST", base+"/v1/projects/"+project+"/agents", map[string]any{})
	if status != 200 {
		t.Fatalf("create an agent = %d %v", status, out)
	}
	agent := out["id"].(string)
	for _, tc := range []struct {
		method, url string
		body        any
		status      int
	}{
		{"GET", base + "/v1/agents/" + agent, nil, 200},
		{"GET", base + "/v1/projects/" + project + "/templates", nil, 200},
		{"POST", base + "/v1/projects/" + project + "/templates/t/versions", map[string]any{}, 403},
		{"GET", base + "/v1/projects/" + other + "/agents", nil, 403},
		{"GET", gwHTTP.URL + "/v1/projects/" + project + "/sessions?agent=" + agent, nil, 200},
		{"POST", gwHTTP.URL + "/v1/agents/" + agent + "/sessions", map[string]any{"harness": "claude-code"}, 403},
	} {
		if status, out := c.do(tc.method, tc.url, tc.body); status != tc.status {
			t.Errorf("%s %s = %d %v, want %d", tc.method, tc.url, status, out, tc.status)
		}
	}
}
