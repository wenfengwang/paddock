// SPDX-License-Identifier: AGPL-3.0-only

package lifecycletest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/wenfengwang/paddock/internal/apisvc/publicapi"
	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
	rtlifecycle "github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/local"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const apiKey = "key"

func buildPaddockd(t *testing.T, goos, goarch string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	repo := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	bin := filepath.Join(t.TempDir(), "paddockd")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/paddockd")
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build paddockd: %v\n%s", err, out)
	}
	return bin
}

func credentialKey(t *testing.T) signedtoken.Keys {
	t.Helper()
	enc, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := signedtoken.ParseKeys(enc)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

type stack struct {
	t       *testing.T
	ctx     context.Context
	rt      *rtlifecycle.Service
	agent   string
	runtime svcv1.RuntimeClient
	api     string
	svcs    *services
	hours   *atomic.Int64
}

// onlyAgent lets the holder of the key reach one agent.
type onlyAgent string

func (onlyAgent) Authenticate(_ context.Context, _ *route.Call, h http.Header) error {
	if h.Get("Authorization") != "Bearer "+apiKey {
		return apierror.Unauthenticated("no credential")
	}
	return nil
}

func (a onlyAgent) Authorize(_ context.Context, c *route.Call) error {
	if c.Agent != string(a) {
		return c.NotFound()
	}
	return nil
}

func newStack(t *testing.T, p sandbox.Provider, daemonAddrs bool, api apiFake, fileWait time.Duration) *stack {
	t.Helper()
	ctx := context.Background()
	logs := &logBuffer{}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("runtime log:\n%s", logs.String())
		}
	})
	hours := &atomic.Int64{}
	now := func() time.Time { return time.Now().Add(time.Duration(hours.Load()) * time.Hour) }
	svcs := newServices(t, p, daemonAddrs, api, slog.New(slog.NewTextHandler(logs, nil)), now, rtlifecycle.Timings{FilePoll: 20 * time.Millisecond, FileWait: fileWait})
	rt := svcs.rt.Lifecycle()
	agent := ids.New("agt")
	if _, err := svcs.gw.Control().CreateAgent(ctx, control.CreateAgent{AgentID: agent, EventID: ids.New("evt"),
		Commit: directorytest.Create(&linkv1.Definition{Harness: "claude-code"}), Requester: user}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svcs.deleteAgent(t, agent) })
	rc := svcv1.NewRuntimeClient(svcs.runtime)

	log := slog.New(slog.NewTextHandler(logs, nil))
	routes := route.New(route.Options{Access: onlyAgent(agent), Now: now, Log: log})
	publicv1.RegisterSandboxServer(routes, publicapi.New(publicapi.Options{Runtime: rc, Now: now, Log: log}))
	hs := httptest.NewServer(routes)
	t.Cleanup(hs.Close)
	return &stack{t: t, ctx: ctx, rt: rt, agent: agent, runtime: rc, api: hs.URL + "/v1/agents/" + agent, svcs: svcs, hours: hours}
}

func (s *services) deleteAgent(t *testing.T, agent string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.gw.Control().DeleteAgent(ctx, agent, ids.New("evt"), user); err != nil {
		t.Errorf("delete the agent: %v", err)
		return
	}
	rt := s.rt.Lifecycle()
	if err := rt.DeleteSandbox(ctx, agent); err != nil {
		t.Errorf("delete the sandbox: %v", err)
		return
	}
	rt.Wait()
	if r, err := rt.Record(ctx, agent); err != nil || r != nil {
		t.Errorf("sandbox cleanup left a record: %+v, %v", r, err)
	}
}

func (s *stack) quietCheck(h *holds) func() bool {
	s.t.Helper()
	token, err := s.svcs.credKey.Issue(signedtoken.AudienceGateway, s.agent, "prj_1", time.Now(), time.Now().Add(24*time.Hour))
	if err != nil {
		s.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(signedtoken.WithBearer(s.ctx, token))
	s.t.Cleanup(cancel)
	client := linkv1.NewDaemonGatewayClient(s.svcs.gateway)
	welcomed := make(chan struct{})
	var once sync.Once
	var asked atomic.Int64
	serve := func() {
		stream, err := client.Connect(ctx)
		if err != nil {
			return
		}
		if err := stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: &linkv1.Hello{
			AgentId: s.agent, DaemonVersion: "0.1.0", ProtocolVersion: link.ProtocolVersion, InstanceId: "inst-1", Start: linkv1.Start_START_FIRST_BOOT,
		}}}); err != nil {
			return
		}
		for {
			f, err := stream.Recv()
			if err != nil {
				return
			}
			if f.GetWelcome() != nil {
				once.Do(func() { close(welcomed) })
			}
			req := f.GetRequest()
			if req.GetQuery() != linkv1.Query_QUERY_WORK {
				continue
			}
			asked.Add(1)
			stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Reply{Reply: &linkv1.Reply{
				RequestId: req.GetRequestId(), Outcome: &linkv1.Reply_Result{Result: &linkv1.QueryResult{Result: &linkv1.QueryResult_Work{Work: &linkv1.Work{Hold: h.holding()}}}},
			}}})
		}
	}
	go func() {
		for ctx.Err() == nil {
			serve()
			time.Sleep(20 * time.Millisecond)
		}
	}()
	select {
	case <-welcomed:
	case <-time.After(time.Minute):
		s.t.Fatal("no Welcome")
	}
	gw := s.svcs.gw.Lifecycle()
	return func() bool {
		s.t.Helper()
		s.hours.Add(1)
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			before := asked.Load()
			slept, err := gw.SleepCheck(s.ctx, s.agent)
			if err != nil {
				s.t.Fatalf("sleep check: %v", err)
			}
			if asked.Load() > before {
				return slept
			}
		}
		s.t.Fatal("no sleep check asked the daemon for its work")
		return false
	}
}

func (s *stack) state() string {
	s.t.Helper()
	r, err := s.rt.Record(s.ctx, s.agent)
	if err != nil {
		s.t.Fatal(err)
	}
	if r == nil {
		return ""
	}
	return r.State
}

func (s *stack) settle(state string) {
	s.t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		r, err := s.rt.Record(s.ctx, s.agent)
		if err != nil {
			s.t.Fatal(err)
		}
		if r != nil && r.State == state && r.Op == nil {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("not %s: %+v", state, r)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// sleep puts the sandbox to sleep after a use, which keeps it awake for 15 seconds (design/spec/263 section 6.3).
func (s *stack) sleep() {
	s.t.Helper()
	if err := s.rt.Sleep(s.ctx, s.agent); !errors.Is(err, rtlifecycle.ErrNotAwake) {
		s.t.Fatalf("a sleep right after a use: %v", err)
	}
	time.Sleep(15 * time.Second)
	if err := s.rt.Sleep(s.ctx, s.agent); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stack) request(ctx context.Context, method, path, body string, header ...string) *http.Response {
	s.t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, s.api+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	return resp
}

func (s *stack) call(method, path, body string, want int, out any) {
	s.t.Helper()
	resp := s.request(s.ctx, method, path, body)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		s.t.Fatalf("%s %s = %d %s, want %d", method, path, resp.StatusCode, b, want)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			s.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
}

type execResult struct {
	ExitCode *int   `json:"exitCode"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

func (s *stack) exec(command ...string) execResult {
	s.t.Helper()
	b, _ := json.Marshal(map[string]any{"command": command})
	run := s.stream("POST", "/exec", string(b))
	defer run.cancel()
	var res execResult
	for {
		line, _ := run.next(s.t, time.Minute)
		kind, data, _ := strings.Cut(line, " ")
		var out struct{ Data string }
		switch err := errors.Join(json.Unmarshal([]byte(data), &out), json.Unmarshal([]byte(data), &res)); {
		case err == nil && kind == "stdout":
			res.Stdout += out.Data
		case err == nil && kind == "stderr":
			res.Stderr += out.Data
		case err == nil && kind == "exit":
			return res
		default:
			s.t.Fatalf("exec %q: %q %v", command, line, err)
		}
	}
}

type events struct {
	lines  chan string
	cancel context.CancelFunc
}

func (s *stack) stream(method, path, body string, header ...string) *events {
	s.t.Helper()
	ctx, cancel := context.WithCancel(s.ctx)
	resp := s.request(ctx, method, path, body, header...)
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		cancel()
		s.t.Fatalf("%s %s = %d %s", method, path, resp.StatusCode, b)
	}
	e := &events{lines: make(chan string, 256), cancel: cancel}
	go func() {
		defer close(e.lines)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		event := ""
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				e.lines <- event + " " + strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	s.t.Cleanup(cancel)
	return e
}

func (e *events) next(t *testing.T, d time.Duration) (string, bool) {
	t.Helper()
	select {
	case l, ok := <-e.lines:
		if !ok {
			t.Fatal("the event stream ended")
		}
		return l, true
	case <-time.After(d):
		return "", false
	}
}

func (e *events) await(t *testing.T, what string, match func(string) bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		if l, ok := e.next(t, time.Until(deadline)); ok && match(l) {
			return
		}
	}
	t.Fatalf("no %s on the stream", what)
}

func (s *stack) writeFile(path, content string) {
	s.t.Helper()
	w, err := s.runtime.WriteFile(s.ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Header{Header: &svcv1.WriteFileHeader{AgentId: s.agent, Path: path}}}); err != nil {
		s.t.Fatal(err)
	}
	if err := w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Data{Data: []byte(content)}}); err != nil {
		s.t.Fatal(err)
	}
	if _, err := w.CloseAndRecv(); err != nil {
		s.t.Fatalf("write %s: %v", path, err)
	}
}

func (s *stack) readFile(path string) string {
	s.t.Helper()
	r, err := s.runtime.ReadFile(s.ctx, &svcv1.ReadFileRequest{AgentId: s.agent, Path: path})
	if err != nil {
		s.t.Fatal(err)
	}
	var out []byte
	for {
		c, err := r.Recv()
		if err == io.EOF {
			return string(out)
		}
		if err != nil {
			s.t.Fatalf("read %s: %v", path, err)
		}
		out = append(out, c.GetData()...)
	}
}

type logBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type holds struct {
	mu  sync.Mutex
	now holdreport.Report
}

func (h *holds) Hold(_ string, r holdreport.Report) holdreport.Answer {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = r
	return holdreport.Answer{Env: map[string]string{"TOKEN": "of the daemon"}}
}

func (h *holds) holding() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now.Execs > 0 || h.now.PTYs > 0
}

func (h *holds) Release(string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = holdreport.Report{}
}

func (h *holds) await(t *testing.T, what string, ok func(holdreport.Report) bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		h.mu.Lock()
		r := h.now
		h.mu.Unlock()
		if ok(r) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no hold report %s: %+v", what, r)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func primitives(t *testing.T, s *stack, h *holds, quiet func() bool, wake func()) {
	if s.state() == rtlifecycle.Awake {
		t.Fatal("the sandbox is awake before any operation")
	}
	if res := s.exec("sh", "-c", "echo hi; echo oops >&2; exit 3"); res.Stdout != "hi\n" || res.Stderr != "oops\n" || res.ExitCode == nil || *res.ExitCode != 3 {
		t.Fatalf("exec %+v", res)
	}
	s.settle(rtlifecycle.Awake)

	missing := s.request(s.ctx, "POST", "/exec", `{"command":["no-such-program"]}`)
	missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound {
		t.Fatalf("a streamed exec of a missing program = %d", missing.StatusCode)
	}

	run := s.stream("POST", "/exec", `{"command":["sh","-c","echo started; until test -f release-exec; do sleep 0.02; done; echo done"]}`)
	if l, _ := run.next(t, time.Minute); l != `stdout {"data":"started\n"}` {
		t.Fatalf("first frame %q", l)
	}
	if h != nil {
		h.await(t, "of the running exec", func(r holdreport.Report) bool { return r.Execs == 1 })
	}
	if quiet != nil && quiet() {
		t.Fatal("the sandbox slept while an exec ran")
	}
	if st := s.state(); st != rtlifecycle.Awake {
		t.Fatalf("the sandbox is %s while an exec runs", st)
	}
	s.writeFile(sandboxlayout.Workspace+"/release-exec", "ready")
	run.await(t, "exit", func(l string) bool { return strings.HasPrefix(l, `exit {"exitCode":0,`) })
	if h != nil {
		h.await(t, "of the exec's end", func(r holdreport.Report) bool { return r.Execs == 0 })
	}

	s.exec("mkdir", "-p", "notes")
	watch := s.stream("GET", "/file-watch?path=notes", "")
	if l, _ := watch.next(t, time.Minute); l != "resync {}" {
		t.Fatalf("first watch frame %q", l)
	}
	s.writeFile(sandboxlayout.Workspace+"/notes/a.txt", "hello")
	watch.await(t, "change of notes/a.txt", func(l string) bool {
		l, ok := strings.CutPrefix(l, `change {"path":"`+sandboxlayout.Workspace+`/notes/a.txt","change":"`)
		return ok && (strings.HasPrefix(l, "created") || strings.HasPrefix(l, "modified"))
	})
	more := make([]*events, 0, 15)
	for range 15 {
		more = append(more, s.stream("GET", "/file-watch?path=notes", ""))
	}
	over := s.request(s.ctx, "GET", "/file-watch?path=notes", "")
	b, _ := io.ReadAll(over.Body)
	over.Body.Close()
	if over.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(b), `"rate_limited"`) {
		t.Fatalf("the 17th watch = %d %s", over.StatusCode, b)
	}
	for _, w := range more {
		w.cancel()
	}
	for deadline := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		missing = s.request(s.ctx, "GET", "/file-watch?path=nowhere", "")
		missing.Body.Close()
		if missing.StatusCode != http.StatusTooManyRequests || time.Now().After(deadline) {
			break
		}
	}
	if missing.StatusCode != http.StatusNotFound {
		t.Fatalf("a watch of a missing directory = %d", missing.StatusCode)
	}
	if got := s.readFile(sandboxlayout.Workspace + "/notes/a.txt"); got != "hello" {
		t.Fatalf("read back %q", got)
	}
	if res := s.exec("cat", "notes/a.txt"); res.Stdout != "hello" {
		t.Fatalf("cat %+v", res)
	}
	watch.cancel()

	var pty struct {
		ID    string `json:"id"`
		State string `json:"state"`
		Cols  int    `json:"cols"`
		Rows  int    `json:"rows"`
	}
	s.call("PUT", "/terminals/tab-1", `{"command":["sh"],"cols":80,"rows":24}`, http.StatusOK, &pty)
	if pty.ID != "tab-1" || pty.State != "running" || pty.Cols != 80 {
		t.Fatalf("pty %+v", pty)
	}
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.api, "http")+"/terminals/tab-1/attach",
		&websocket.DialOptions{Subprotocols: []string{"paddock.terminal.v1", "bearer." + apiKey}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if h != nil {
		h.await(t, "of the attached client", func(r holdreport.Report) bool { return r.PTYs == 1 })
	}
	if quiet != nil && quiet() {
		t.Fatal("the sandbox slept while a client was attached to a PTY")
	}
	if st := s.state(); st != rtlifecycle.Awake {
		t.Fatalf("the sandbox is %s while a client is attached", st)
	}
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"resize":{"cols":100,"rows":30}}`)); err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, []byte("stty size\n")); err != nil {
		t.Fatal(err)
	}
	var screen strings.Builder
	for !strings.Contains(screen.String(), "30 100") {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("read the PTY: %v; screen %q", err, screen.String())
		}
		if typ == websocket.MessageBinary {
			screen.Write(b)
		}
	}
	s.call("GET", "/terminals/tab-1", "", http.StatusOK, &pty)
	if pty.Cols != 100 || pty.Rows != 30 {
		t.Fatalf("pty after the resize %+v", pty)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, []byte("exit\n")); err != nil {
		t.Fatal(err)
	}
	for {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("no exit frame: %v", err)
		}
		if typ == websocket.MessageText {
			if string(b) != `{"exit":{"exitCode":0}}` {
				t.Fatalf("exit frame %s", b)
			}
			break
		}
	}
	if _, _, err := ws.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("the WebSocket's end: %v", err)
	}
	if h != nil {
		h.await(t, "of the detached client", func(r holdreport.Report) bool { return r.PTYs == 0 })
	}
	s.call("DELETE", "/terminals/tab-1", "", http.StatusNoContent, nil)
	s.call("GET", "/terminals/tab-1", "", http.StatusNotFound, nil)

	if quiet == nil {
		s.sleep()
	} else if !quiet() {
		t.Fatal("the sandbox did not sleep once every hold was released")
	}
	s.settle(rtlifecycle.Sleeping)
	s.call("GET", "/terminals", "", http.StatusServiceUnavailable, nil)
	watch = s.stream("GET", "/file-watch", "")
	if l, ok := watch.next(t, 2*time.Second); ok {
		t.Fatalf("a watch on a sleeping sandbox sent %q", l)
	}
	if st := s.state(); st != rtlifecycle.Sleeping {
		t.Fatalf("a watch woke the sandbox: %s", st)
	}
	if wake != nil {
		wake()
	}
	if res := s.exec("echo", "awake"); res.Stdout != "awake\n" {
		t.Fatalf("exec after the sleep %+v", res)
	}
	if l, _ := watch.next(t, time.Minute); l != "resync {}" {
		t.Fatalf("the watch's frame after the wake %q", l)
	}
}

func TestSandboxPrimitivesOnTheLocalProvider(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("PTYs and file watch need Linux")
	}
	bin := buildPaddockd(t, runtime.GOOS, runtime.GOARCH)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := local.New(local.Config{Home: home, Daemon: bin, PathDirs: []string{"/usr/bin", "/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	s := newStack(t, p, false, apiFake{}, 30*time.Second)
	logs := func() (text string) {
		dir := filepath.Join(home, "agents", s.agent, "var/lib/paddock/log")
		files, _ := filepath.Glob(filepath.Join(dir, "*.log"))
		for _, f := range append(files, filepath.Join(dir, "sandbox/sandbox.log")) {
			b, _ := os.ReadFile(f)
			text += filepath.Base(f) + ":\n" + string(b)
		}
		return text
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs())
		}
	})
	h := &holds{}
	socket := local.SocketPath(local.SocketDir(os.Getenv), home, s.agent, local.RolePlatform)
	serveHolds := func() {
		ln, err := net.Listen("unix", socket)
		if err != nil {
			t.Error(err)
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			holdreport.Serve(ctx, ln, h)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
			os.Remove(socket)
		})
	}
	// The daemon comes after the first command, which waits for it.
	late := func() {
		os.Remove(socket)
		refused := func() int { return strings.Count(logs(), "the daemon is not connected") }
		before := refused()
		go func() {
			for refused() == before {
				if t.Context().Err() != nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			serveHolds()
		}()
	}
	late()
	primitives(t, s, h, s.quietCheck(h), late)
	if res := s.exec("sh", "-c", "echo $TOKEN"); res.Stdout != "of the daemon\n" {
		t.Fatalf("the secret in an exec %+v", res)
	}
	if _, err := os.Stat(filepath.Join(home, "agents", s.agent, "home/user/workspace/notes/a.txt")); err != nil {
		t.Fatalf("the file is not in the sandbox's workspace: %v", err)
	}
}

func TestACommandShowsWhyTheDaemonDoesNotRun(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := local.New(local.Config{Home: home, Daemon: buildPaddockd(t, runtime.GOOS, runtime.GOARCH), PathDirs: []string{"/usr/bin", "/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	s := newStack(t, p, false, apiFake{}, 30*time.Second)
	logs := filepath.Join(home, "agents", s.agent, "var/lib/paddock/log")
	res := s.exec("tail", "-n", "1", filepath.Join(logs, "paddockd.log"))
	if res.Stderr != "paddock: the agent's daemon does not run, so this program has none of the agent's secrets. The files in "+logs+" say why.\n" ||
		!strings.Contains(res.Stdout, "PADDOCK_AGENT_ID and PADDOCK_GATEWAY_ADDR are required") {
		t.Fatalf("%+v", res)
	}
}
