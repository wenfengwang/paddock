// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"gopkg.in/yaml.v3"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"

	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
)

func TestMain(m *testing.M) {
	flag.Set("test.parallel", strconv.Itoa(min(48, 4*runtime.GOMAXPROCS(0)))) // most of them wait most of the time, each for an agent of its own
	dir, err := os.MkdirTemp("", "localserver")
	if err != nil {
		panic(err)
	}
	builds = dir
	code := pgtest.Run(m)
	os.RemoveAll(dir)
	os.Exit(code)
}

var builds string

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type server struct {
	home     Home
	file     testFile
	config   *config.File
	base     string
	grpcAddr string
	logs     *syncBuffer
	stop     func() time.Duration
	key      string
	project  string
}

func startServer(t *testing.T, databaseURL, host string) *server {
	t.Helper()
	fake := e2bfake.New()
	t.Cleanup(fake.Close)
	ls := porttest.Listeners{}
	tf := newTestFile(t, ls.Bind(t, host), ls.Bind(t, host), databaseURL)
	return runServer(t, tf, Options{Home: t.TempDir(), Listen: ls.Listen, Getenv: env(map[string]string{"PATH": os.Getenv("PATH")}),
		Sandbox: fake.Provider()}, 30*time.Second, 20*time.Second)
}

func runServer(t *testing.T, tf testFile, opts Options, startup, shutdown time.Duration) *server {
	t.Helper()
	f := loadTestFile(t, tf.write(t, opts.Home))
	s := &server{home: Home{Dir: opts.Home}, file: tf, config: f, base: BaseURL(f.Server.Listen.HTTP),
		grpcAddr: dialAddr(f.Server.Listen.GRPC), logs: &syncBuffer{}, key: f.Keys.DeploymentSecret.Value()}
	opts.Stdout = s.logs
	ctx, cancel := context.WithCancel(context.Background())
	ready, stopWaiting := context.WithTimeout(ctx, startup)
	defer stopWaiting()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, opts)
		stopWaiting()
	}()
	s.stop = sync.OnceValue(func() time.Duration {
		start := time.Now()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run = %v", err)
			}
		case <-time.After(shutdown):
			t.Error("Run did not return")
		}
		return time.Since(start)
	})
	t.Cleanup(func() {
		s.stop()
		if t.Failed() {
			t.Logf("server log:\n%s", s.logs)
		}
	})
	for {
		ok, err := s.home.healthy(ready, s.base+"/healthz")
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			break
		}
		select {
		case <-ready.Done():
			t.Fatalf("server not healthy: %v", ready.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	project, err := os.ReadFile(s.home.LocalProjectFile())
	if err != nil || len(project) == 0 {
		t.Fatalf("local project %q, %v", project, err)
	}
	s.project = strings.TrimSpace(string(project))
	return s
}

type operation struct{ method, path, service string }

func operations(t *testing.T) []operation {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "api", "openapi", "paddock.v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	gateway := http.NewServeMux()
	for _, p := range public.New(public.Options{}).Patterns() {
		gateway.Handle(p, http.NotFoundHandler())
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	var ops []operation
	for path, methods := range doc.Paths {
		for method := range methods {
			switch method {
			case "get", "post", "put", "patch", "delete":
			default:
				continue
			}
			op := operation{strings.ToUpper(method), param.ReplaceAllString(path, "x1"), "api"}
			if _, pattern := gateway.Handler(httptest.NewRequest(op.method, op.path, nil)); pattern != "" {
				op.service = "gateway"
			}
			ops = append(ops, op)
		}
	}
	if len(ops) < 40 {
		t.Fatalf("%d operations, want at least 40", len(ops))
	}
	return ops
}

func call(t *testing.T, method, url string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func TestAllServicesInOneProcess(t *testing.T) {
	s := startServer(t, pgtest.URL(t), DefaultHost)
	for _, op := range operations(t) {
		resp, _ := call(t, op.method, s.base+op.path)
		if got := resp.Header.Get("X-Paddock-Service"); got != op.service {
			t.Errorf("%s %s: answered by %q (status %d), want %q", op.method, op.path, got, resp.StatusCode, op.service)
		}
	}
	resp, body := call(t, http.MethodGet, s.base+"/v2/nothing")
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, `"not_found"`) {
		t.Errorf("unknown path = %d %s", resp.StatusCode, body)
	}
	for _, name := range []string{"api", "gateway", "runtime"} {
		resp, body := call(t, http.MethodGet, s.base+"/healthz/"+name)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"service":"`+name+`"`) {
			t.Errorf("/healthz/%s = %d %s", name, resp.StatusCode, body)
		}
	}
	resp, _ = call(t, http.MethodOptions, s.base+"/v1/agents")
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("preflight = %d %v", resp.StatusCode, resp.Header)
	}
	resp, _ = call(t, http.MethodPost, s.base+"/models/v1/messages")
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("X-Should-Retry") != "false" || resp.Header.Get("X-Paddock-Service") != "models" {
		t.Errorf("the model endpoint without a credential = %d %v", resp.StatusCode, resp.Header)
	}

	runtimeKeys := s.config.Keys.Runtime.Keys()
	cred, _ := runtimeKeys.Issue(signedtoken.AudienceGateway, "agt_01h455vb4pex5vsknk084sn02q", "prj_01h455vb4pex5vsknk084sn02q", time.Now(), time.Now().Add(time.Hour))
	conn, err := grpc.NewClient(s.grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	noExpiry, err := runtimeKeys.Sign(signedtoken.Claims{Audience: signedtoken.AudienceModels, Subject: "agt_01h455vb4pex5vsknk084sn02q", Project: "prj_01h455vb4pex5vsknk084sn02q", IssuedAt: time.Now().Unix()})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, s.base+"/models/v1/messages", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+noExpiry)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a models credential without expiry: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
	sctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+cred)
	stream, err := linkv1.NewDaemonGatewayClient(conn).Connect(sctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	sse, err := http.Get(s.base + "/v1/sessions/ses_1/stream")
	if err == nil {
		defer sse.Body.Close()
	}

	d := s.stop()
	if d > localShutdown/2 {
		t.Fatalf("shutdown took %v with a daemon stream open", d)
	}
	if _, err := stream.Recv(); err == nil {
		t.Fatal("the daemon stream outlived the server")
	}
	for _, line := range strings.Split(strings.TrimSpace(s.logs.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("a log line is not JSON: %q", line)
		}
		if _, ok := rec["service"]; !ok {
			t.Fatalf("a log line has no service: %q", line)
		}
		for _, secret := range append(s.file.secrets(), cred) {
			if strings.Contains(line, secret) {
				t.Fatalf("a log line carries a secret: %q", line)
			}
		}
	}
	if b, err := os.ReadFile(s.home.ServerLog()); err != nil || !strings.Contains(string(b), `"service":"gateway"`) {
		t.Fatalf("server.log: %v", err)
	}
	if _, err := os.Stat(s.home.StateFile()); !os.IsNotExist(err) {
		t.Fatalf("%s outlived the server", s.home.StateFile())
	}
}

func TestSecondServerOnAHomeIsRefused(t *testing.T) {
	s := startServer(t, pgtest.URL(t), DefaultHost)
	err := Run(context.Background(), Options{Home: s.home.Dir, Stdout: io.Discard})
	if err != ErrRunning {
		t.Fatalf("second Run = %v", err)
	}
	if _, err := os.Stat(s.home.ErrorFile()); !os.IsNotExist(err) {
		t.Fatal("a refused second run wrote the running server's error file")
	}
	st, err := GetStatus(s.home.Dir, "")
	if err != nil || !st.Running || st.PID != os.Getpid() || st.BaseURL != s.base || st.ConfigChanged {
		t.Fatalf("status = %+v, %v", st, err)
	}
	s.file.section("deployment")["log_level"] = "debug"
	s.file.write(t, s.home.Dir)
	if st, err := GetStatus(s.home.Dir, ""); err != nil || !st.ConfigChanged {
		t.Fatalf("status after a change = %+v, %v", st, err)
	}
}

func runOnce(t *testing.T, edit func(testFile)) (Home, error) {
	t.Helper()
	home := Home{Dir: t.TempDir()}
	ls := porttest.Listeners{}
	tf := newTestFile(t, ls.Bind(t, DefaultHost), ls.Bind(t, DefaultHost), pgtest.URL(t))
	edit(tf)
	tf.write(t, home.Dir)
	err := Run(context.Background(), Options{Home: home.Dir, Listen: ls.Listen, Stdout: io.Discard, Getenv: env(map[string]string{"PATH": t.TempDir()})})
	return home, err
}

func TestAFileWithProblemsFailsTheRun(t *testing.T) {
	home, err := runOnce(t, func(f testFile) {
		f.section("deployment")["public_url"] = "https://x.example/v1/"
		f.section("models")["listen"] = ":4000"
	})
	if err == nil || !strings.Contains(err.Error(), "deployment.public_url: ") || !strings.Contains(err.Error(), "models.listen: not used by paddock server") {
		t.Fatalf("Run = %v", err)
	}
	if b, rerr := os.ReadFile(home.ErrorFile()); rerr != nil || strings.TrimSpace(string(b)) != err.Error() {
		t.Fatalf("the error file = %q, %v", b, rerr)
	}
}

func TestMissingDaemonFailsTheStart(t *testing.T) {
	_, err := runOnce(t, func(testFile) {})
	if err == nil || !strings.Contains(err.Error(), "paddockd not found") {
		t.Fatalf("Run = %v", err)
	}
}

func nonLoopbackIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("interface addresses: %v", err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			return n.IP.String()
		}
	}
	t.Skip("no non-loopback IPv4 address")
	return ""
}

func reachable(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func TestServerListensOnTheConfiguredHost(t *testing.T) {
	ip := nonLoopbackIPv4(t)
	db := pgtest.URL(t)
	loopback := startServer(t, db, DefaultHost)
	if reachable(net.JoinHostPort(ip, strings.TrimPrefix(loopback.base, "http://127.0.0.1:"))) {
		t.Fatal("the default server answers on a non-loopback address")
	}
	loopback.stop()

	s := startServer(t, db, "0.0.0.0")
	port := strings.TrimPrefix(s.base, "http://127.0.0.1:")
	resp, body := call(t, http.MethodGet, "http://"+net.JoinHostPort(ip, port)+"/healthz")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz on %s = %d %s", ip, resp.StatusCode, body)
	}
	if !reachable(net.JoinHostPort(ip, strings.TrimPrefix(s.grpcAddr, "127.0.0.1:"))) {
		t.Fatal("the gRPC listener is not on the configured host")
	}
	st, err := GetStatus(s.home.Dir, "")
	if err != nil || st.BaseURL != s.base {
		t.Fatalf("status = %+v, %v", st, err)
	}
}

func TestRunInstallsTheHarnessesOnlyWhenAsked(t *testing.T) {
	tools := t.TempDir()
	writeScript(t, filepath.Join(tools, "node"), "echo v24.0.0\n")
	writeScript(t, filepath.Join(tools, "npm"), `
echo run >> "$(dirname "$0")/npm.log"
prefix="$3"
for pkg in "$@"; do :; done
case "$pkg" in @anthropic-ai/*) cli=claude ;; @openai/*) cli=codex ;; *) echo "registry unreachable" >&2; exit 1 ;; esac
mkdir -p "$prefix/node_modules/.bin"
printf '#!/bin/sh\necho "%s"\n' "${pkg##*@}" > "$prefix/node_modules/.bin/$cli"
chmod +x "$prefix/node_modules/.bin/$cli"
`)
	home, database := t.TempDir(), pgtest.URL(t)
	start := func(install bool) *server {
		fake := e2bfake.New()
		t.Cleanup(fake.Close)
		ls := porttest.Listeners{}
		tf := newTestFile(t, ls.Bind(t, DefaultHost), ls.Bind(t, DefaultHost), database)
		return runServer(t, tf, Options{Home: home, InstallHarnesses: install, Listen: ls.Listen, Sandbox: fake.Provider(),
			Getenv: env(map[string]string{"PATH": tools + string(os.PathListSeparator) + os.Getenv("PATH")})}, 30*time.Second, 20*time.Second)
	}
	installs := func() int {
		b, _ := os.ReadFile(filepath.Join(tools, "npm.log"))
		return strings.Count(string(b), "run")
	}

	s := start(false)
	s.stop()
	if n := installs(); n != 0 || len(s.home.InstalledHarnesses()) != 0 {
		t.Fatalf("a run that was not asked to ran npm %d times", n)
	}
	s = start(true)
	s.stop()
	if got := s.home.InstalledHarnesses(); len(got) != 2 || got[0].CLI != "claude" || got[1].CLI != "codex" {
		t.Fatalf("installed %+v", got)
	}
	if !strings.Contains(s.logs.String(), "registry unreachable") {
		t.Error("the harness that could not be installed is not in the log")
	}
	before := installs()
	start(true).stop()
	if n := installs() - before; n != 1 {
		t.Fatalf("the next start ran npm %d times, want once, for the harness that is missing", n)
	}
}
