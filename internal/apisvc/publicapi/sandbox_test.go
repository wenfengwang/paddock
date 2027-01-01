// SPDX-License-Identifier: AGPL-3.0-only

package publicapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wenfengwang/paddock/internal/apisvc/publicapi"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

const agent = "agt_01JEXAMPLE0000000000000000"

type fakeRuntime struct {
	svcv1.UnimplementedRuntimeServer

	mu        sync.Mutex
	states    map[string]string
	err       error
	frames    []*svcv1.ExecFrame
	block     bool
	cancelled chan struct{}
	execs     []*svcv1.ExecRequest
	ptys      map[string]*svcv1.Pty
	resizes   []*svcv1.PtyResize
	watched   []string
	changes   []*svcv1.WatchChange
}

func (f *fakeRuntime) GetSandboxStates(_ context.Context, r *svcv1.GetSandboxStatesRequest) (*svcv1.GetSandboxStatesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for _, id := range r.GetAgentIds() {
		if s, ok := f.states[id]; ok {
			out[id] = s
		}
	}
	return &svcv1.GetSandboxStatesResponse{States: out}, nil
}

func (f *fakeRuntime) Exec(r *svcv1.ExecRequest, stream svcv1.Runtime_ExecServer) error {
	f.mu.Lock()
	f.execs = append(f.execs, r)
	err, frames, block := f.err, f.frames, f.block
	f.mu.Unlock()
	if err != nil {
		return err
	}
	stream.SendHeader(metadata.MD{})
	for _, fr := range frames {
		if err := stream.Send(fr); err != nil {
			return err
		}
	}
	if block {
		<-stream.Context().Done()
		close(f.cancelled)
	}
	return nil
}

func (f *fakeRuntime) OpenPty(_ context.Context, r *svcv1.OpenPtyRequest) (*svcv1.Pty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if p, ok := f.ptys[r.GetId()]; ok {
		if p.GetCols() != r.GetCols() {
			return nil, status.Error(codes.AlreadyExists, "exists")
		}
		return p, nil
	}
	p := &svcv1.Pty{Id: r.GetId(), Command: []string{"bash", "-l"}, Cwd: "/home/user/workspace", Cols: r.GetCols(), Rows: r.GetRows(),
		State: "running", CreatedAt: timestamppb.New(time.Date(2026, 12, 3, 10, 0, 0, 120e6, time.UTC))}
	f.ptys[r.GetId()] = p
	return p, nil
}

func (f *fakeRuntime) ListPtys(context.Context, *svcv1.ListPtysRequest) (*svcv1.ListPtysResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := &svcv1.ListPtysResponse{}
	for _, p := range f.ptys {
		out.Ptys = append(out.Ptys, p)
	}
	slices.SortFunc(out.Ptys, func(a, b *svcv1.Pty) int { return strings.Compare(a.GetId(), b.GetId()) })
	return out, nil
}

func (f *fakeRuntime) GetPty(_ context.Context, r *svcv1.GetPtyRequest) (*svcv1.Pty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.ptys[r.GetId()]; ok {
		return p, nil
	}
	return nil, status.Error(codes.NotFound, "no pty")
}

func (f *fakeRuntime) ClosePty(_ context.Context, r *svcv1.ClosePtyRequest) (*svcv1.ClosePtyResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.ptys[r.GetId()]; !ok {
		return nil, status.Error(codes.NotFound, "no pty")
	}
	delete(f.ptys, r.GetId())
	return &svcv1.ClosePtyResponse{}, nil
}

func (f *fakeRuntime) AttachPty(stream svcv1.Runtime_AttachPtyServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	f.mu.Lock()
	_, ok := f.ptys[first.GetAttach().GetId()]
	f.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "no pty")
	}
	stream.SendHeader(metadata.MD{})
	if err := stream.Send(&svcv1.PtyOutput{Output: &svcv1.PtyOutput_Data{Data: []byte("scrollback$ ")}}); err != nil {
		return err
	}
	for {
		in, err := stream.Recv()
		if err != nil {
			return nil
		}
		switch x := in.GetInput().(type) {
		case *svcv1.PtyInput_Resize:
			f.mu.Lock()
			f.resizes = append(f.resizes, x.Resize)
			f.mu.Unlock()
		case *svcv1.PtyInput_Data:
			if string(x.Data) == "exit\n" {
				return stream.Send(&svcv1.PtyOutput{Output: &svcv1.PtyOutput_Exit{Exit: &svcv1.PtyExit{ExitCode: proto.Int32(0)}}})
			}
			if err := stream.Send(&svcv1.PtyOutput{Output: &svcv1.PtyOutput_Data{Data: x.Data}}); err != nil {
				return err
			}
		}
	}
}

func (f *fakeRuntime) Watch(r *svcv1.WatchRequest, stream svcv1.Runtime_WatchServer) error {
	f.mu.Lock()
	f.watched = append(f.watched, r.GetPath())
	err, changes := f.err, f.changes
	f.mu.Unlock()
	if err != nil {
		return err
	}
	stream.SendHeader(metadata.MD{})
	stream.Send(&svcv1.WatchFrame{Frame: &svcv1.WatchFrame_Resync{Resync: &svcv1.WatchResync{}}})
	for _, c := range changes {
		stream.Send(&svcv1.WatchFrame{Frame: &svcv1.WatchFrame_Change{Change: c}})
	}
	<-stream.Context().Done()
	return nil
}

type fixture struct {
	rt  *fakeRuntime
	url string
}

type access struct{}

func (access) Authenticate(_ context.Context, c *route.Call, h http.Header) error {
	token := func(session string, g []string) {
		c.Token = &signedtoken.Claims{Project: "prj_1", Agents: []string{agent}, Session: session, Grants: g, ExpiresAt: time.Now().Add(time.Hour).Unix()}
	}
	switch h.Get("Authorization") {
	case "Bearer key":
	case "Bearer sandbox":
		token("", []string{"terminal"})
	case "Bearer narrowed":
		token("ses_1", []string{"terminal", "files:read"})
	case "Bearer files":
		token("", []string{"files:read"})
	case "Bearer bare":
		token("", nil)
	default:
		return apierror.Unauthenticated("")
	}
	return nil
}

func (access) Authorize(_ context.Context, c *route.Call) error {
	if c.Agent != agent {
		return c.NotFound()
	}
	if c.Project = "prj_1"; c.Token != nil {
		return c.TokenReaches()
	}
	return nil
}

func start(t *testing.T) *fixture {
	t.Helper()
	rt := &fakeRuntime{states: map[string]string{agent: "awake"}, ptys: map[string]*svcv1.Pty{}, cancelled: make(chan struct{})}
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	svcv1.RegisterRuntimeServer(srv, rt)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///runtime", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	usual := route.Heartbeat
	route.Heartbeat = 50 * time.Millisecond
	t.Cleanup(func() { route.Heartbeat = usual })
	routes := route.New(route.Options{Access: access{}, Now: time.Now, Log: slog.New(slog.DiscardHandler)})
	publicv1.RegisterSandboxServer(routes, publicapi.New(publicapi.Options{Runtime: svcv1.NewRuntimeClient(conn)}))
	hs := httptest.NewServer(routes)
	t.Cleanup(hs.Close)
	return &fixture{rt: rt, url: hs.URL + "/v1/agents/" + agent}
}

func (f *fixture) do(t *testing.T, method, path, cred, body string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, f.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if cred != "" {
		req.Header.Set("Authorization", "Bearer "+cred)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func errorCode(t *testing.T, body string) (string, string) {
	t.Helper()
	var e struct {
		Error struct {
			Code   string `json:"code"`
			Reason string `json:"reason"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &e); err != nil {
		t.Fatalf("error body %q: %v", body, err)
	}
	return e.Error.Code, e.Error.Reason
}

func expectError(t *testing.T, resp *http.Response, body string, status int, code string) string {
	t.Helper()
	got, reason := errorCode(t, body)
	if resp.StatusCode != status || got != code {
		t.Fatalf("got %d %s, want %d %s: %s", resp.StatusCode, got, status, code, body)
	}
	return reason
}

func readSSE(t *testing.T, r io.Reader, n int) []string {
	t.Helper()
	sc := bufio.NewScanner(r)
	var out []string
	var event string
	for len(out) < n && sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			out = append(out, event+" "+strings.TrimPrefix(line, "data: "))
		}
	}
	return out
}

func TestExec(t *testing.T) {
	f := start(t)
	f.rt.frames = []*svcv1.ExecFrame{
		{Frame: &svcv1.ExecFrame_Stdout{Stdout: "a"}},
		{Frame: &svcv1.ExecFrame_Stderr{Stderr: "b"}},
		{Frame: &svcv1.ExecFrame_Exit{Exit: &svcv1.ExecExit{Signal: proto.String("SIGKILL"), DurationMs: 1000}}},
	}
	resp, body := f.do(t, "POST", "/exec", "sandbox", `{"command":["sh","-c","x"],"cwd":"app","env":{"A":"1"},"stdin":"in","timeoutSeconds":5}`,
		"Idempotency-Key", "k1")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	want := []string{`stdout {"data":"a"}`, `stderr {"data":"b"}`, `exit {"exitCode":null,"signal":"SIGKILL","durationMs":1000}`}
	if got := readSSE(t, strings.NewReader(body), 3); !slices.Equal(got, want) {
		t.Fatalf("frames %q", got)
	}
	got := f.rt.execs[0]
	if got.GetAgentId() != agent || got.GetCwd() != "app" || got.GetEnv()["A"] != "1" || got.GetStdin() != "in" || got.GetTimeoutSeconds() != 5 {
		t.Fatalf("exec request %v", got)
	}
}

func TestAnExecEndsWithTheErrorThatStoppedIt(t *testing.T) {
	f := start(t)
	f.rt.frames = []*svcv1.ExecFrame{{Frame: &svcv1.ExecFrame_Stdout{Stdout: "a"}}}
	f.rt.states[agent] = "lost"
	req, _ := http.NewRequest("POST", f.url+"/exec", strings.NewReader(`{"command":["x"]}`))
	req.Header.Set("Authorization", "Bearer sandbox")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := readSSE(t, resp.Body, 2)
	if got[0] != `stdout {"data":"a"}` || !strings.HasPrefix(got[1], `error {"status":409,"error":{"code":"conflict","reason":"sandbox_lost",`) || !strings.Contains(got[1], `"retryable":false`) {
		t.Fatalf("frames %q", got)
	}
}

func TestClosingAnExecCancelsIt(t *testing.T) {
	f := start(t)
	f.rt.block = true
	f.rt.frames = []*svcv1.ExecFrame{{Frame: &svcv1.ExecFrame_Stdout{Stdout: "started"}}}
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", f.url+"/exec", strings.NewReader(`{"command":["sleep","60"]}`))
	req.Header.Set("Authorization", "Bearer key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := readSSE(t, resp.Body, 1); len(got) != 1 {
		t.Fatalf("frames %q", got)
	}
	cancel()
	resp.Body.Close()
	select {
	case <-f.rt.cancelled:
	case <-time.After(time.Minute):
		t.Fatal("the runtime's exec was not cancelled")
	}
}

func TestExecRefusals(t *testing.T) {
	f := start(t)
	for _, c := range []struct {
		name, cred, body string
		header           []string
		status           int
		code             string
	}{
		{"no credential", "", `{"command":["x"]}`, nil, 401, "unauthenticated"},
		{"token without the terminal grant", "files", `{"command":["x"]}`, nil, 403, "forbidden"},
		{"token narrowed to a session", "narrowed", `{"command":["x"]}`, nil, 403, "forbidden"},
		{"no command", "key", `{"command":[]}`, nil, 400, "invalid_request"},
		{"timeout", "key", `{"command":["x"],"timeoutSeconds":3601}`, nil, 400, "invalid_request"},
		{"unknown field", "key", `{"command":["x"],"shell":true}`, nil, 400, "invalid_request"},
		{"no body", "key", ``, nil, 400, "invalid_request"},
		{"too large", "key", `{"command":["` + strings.Repeat("x", 1<<20) + `"]}`, nil, 413, "payload_too_large"},
		{"bad key", "key", `{"command":["x"]}`, []string{"Idempotency-Key", strings.Repeat("k", 256)}, 400, "invalid_request"},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, body := f.do(t, "POST", "/exec", c.cred, c.body, c.header...)
			expectError(t, resp, body, c.status, c.code)
		})
	}
	if len(f.rt.execs) != 0 {
		t.Fatalf("a refused exec ran: %v", f.rt.execs)
	}
}

func TestTerminalGrantExecs(t *testing.T) {
	f := start(t)
	f.rt.frames = []*svcv1.ExecFrame{{Frame: &svcv1.ExecFrame_Exit{Exit: &svcv1.ExecExit{ExitCode: proto.Int32(0)}}}}
	if resp, body := f.do(t, "POST", "/exec", "sandbox", `{"command":["true"]}`); resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}

func TestEveryResponseHasARequestID(t *testing.T) {
	f := start(t)
	f.rt.frames = []*svcv1.ExecFrame{{Frame: &svcv1.ExecFrame_Exit{Exit: &svcv1.ExecExit{ExitCode: proto.Int32(0)}}}}
	ok, _ := f.do(t, "POST", "/exec", "key", `{"command":["true"]}`)
	refused, _ := f.do(t, "POST", "/exec", "", `{"command":["true"]}`)
	listed, _ := f.do(t, "GET", "/terminals", "key", "")
	for _, resp := range []*http.Response{ok, refused, listed} {
		if !strings.HasPrefix(resp.Header.Get("Request-Id"), "req_") {
			t.Fatalf("%d: Request-Id %q", resp.StatusCode, resp.Header.Get("Request-Id"))
		}
	}
	if ok.StatusCode != 200 || refused.StatusCode != 401 {
		t.Fatalf("statuses %d %d", ok.StatusCode, refused.StatusCode)
	}
}

func TestCwdIsAPath(t *testing.T) {
	f := start(t)
	for _, cwd := range []string{"/../..", "a/../b", "a//b", "a\x00b"} {
		resp, body := f.do(t, "POST", "/exec", "key", `{"command":["x"],"cwd":"`+cwd+`"}`)
		expectError(t, resp, body, 400, "invalid_request")
		resp, body = f.do(t, "PUT", "/terminals/p1", "key", `{"cwd":"`+cwd+`"}`)
		expectError(t, resp, body, 400, "invalid_request")
	}
	if len(f.rt.execs) != 0 || len(f.rt.ptys) != 0 {
		t.Fatalf("a refused cwd ran: %v %v", f.rt.execs, f.rt.ptys)
	}
}

func TestStreamedExecRefusedBeforeItStarts(t *testing.T) {
	f := start(t)
	f.rt.err = status.Error(codes.NotFound, "exec: no such program")
	resp, body := f.do(t, "POST", "/exec", "key", `{"command":["missing"]}`)
	expectError(t, resp, body, 404, "not_found")
}

func TestWatchRefusedBeforeItStarts(t *testing.T) {
	f := start(t)
	f.rt.err = status.Error(codes.ResourceExhausted, "watch: 16 watches run already")
	resp, body := f.do(t, "GET", "/file-watch?path=src", "files", "")
	expectError(t, resp, body, 429, "rate_limited")
}

func TestRuntimeErrors(t *testing.T) {
	f := start(t)
	for _, c := range []struct {
		name   string
		err    error
		state  string
		status int
		code   string
		reason string
	}{
		{"lost", status.Error(codes.FailedPrecondition, "lost"), "lost", 409, "conflict", "sandbox_lost"},
		{"missing cwd", status.Error(codes.FailedPrecondition, "no dir"), "awake", 400, "invalid_request", ""},
		{"too many", status.Error(codes.ResourceExhausted, "16 run"), "awake", 429, "rate_limited", ""},
		{"no command", status.Error(codes.NotFound, "x"), "awake", 404, "not_found", ""},
		{"wake timed out", status.Error(codes.Unavailable, "x"), "sleeping", 503, "unavailable", "provider_unreachable"},
		{"wake deadline", status.Error(codes.DeadlineExceeded, "x"), "", 503, "unavailable", "provider_unreachable"},
		{"unreachable", status.Error(codes.Unavailable, "x"), "awake", 503, "unavailable", "disconnected"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f.rt.mu.Lock()
			f.rt.err, f.rt.states[agent] = c.err, c.state
			f.rt.mu.Unlock()
			resp, body := f.do(t, "POST", "/exec", "key", `{"command":["x"]}`)
			reason := expectError(t, resp, body, c.status, c.code)
			if c.reason != "" && reason != c.reason {
				t.Fatalf("reason %q: %s", reason, body)
			}
			if c.status == 429 && resp.Header.Get("Retry-After") != "1" {
				t.Fatalf("Retry-After %q", resp.Header.Get("Retry-After"))
			}
		})
	}
	resp, body := f.do(t, "GET", "/terminals", "key", "")
	if reason := expectError(t, resp, body, 503, "unavailable"); reason != "disconnected" {
		t.Fatalf("list while unreachable: %s", body)
	}
}

func TestPtyRoutes(t *testing.T) {
	f := start(t)
	resp, body := f.do(t, "PUT", "/terminals/tab-1", "sandbox", `{"cols":80,"rows":24}`)
	want := `{"id":"tab-1","command":["bash","-l"],"cwd":"/home/user/workspace","cols":80,"rows":24,"state":"running","exitCode":null,"attached":false,"createdAt":"2026-12-03T10:00:00.120Z","foreground":null}`
	if resp.StatusCode != 200 || body != want {
		t.Fatalf("open %d %s", resp.StatusCode, body)
	}
	if resp, body := f.do(t, "PUT", "/terminals/tab-1", "sandbox", `{"cols":80,"rows":24}`); resp.StatusCode != 200 || body != want {
		t.Fatalf("open again %d %s", resp.StatusCode, body)
	}
	resp, body = f.do(t, "PUT", "/terminals/tab-1", "sandbox", `{"cols":100,"rows":24}`)
	expectError(t, resp, body, 409, "conflict")
	resp, body = f.do(t, "PUT", "/terminals/bad%20id", "sandbox", `{}`)
	expectError(t, resp, body, 400, "invalid_request")
	resp, body = f.do(t, "PUT", "/terminals/tab-2", "bare", `{}`)
	expectError(t, resp, body, 403, "forbidden")
	for _, id := range []string{"tab-2", "tab-3"} {
		if resp, body := f.do(t, "PUT", "/terminals/"+id, "key", `{}`); resp.StatusCode != 200 {
			t.Fatalf("open %s: %d %s", id, resp.StatusCode, body)
		}
	}
	resp, body = f.do(t, "PUT", "/terminals/tab-4", "key", `{"cols":0}`)
	expectError(t, resp, body, 400, "invalid_request")
	resp, body = f.do(t, "GET", "/terminals", "key", "")
	if resp.StatusCode != 200 {
		t.Fatalf("list %d %s", resp.StatusCode, body)
	}
	var list map[string][]struct {
		ID string `json:"id"`
	}
	json.Unmarshal([]byte(body), &list)
	var ids []string
	for _, p := range list["data"] {
		ids = append(ids, p.ID)
	}
	if len(list) != 1 || !slices.Equal(ids, []string{"tab-1", "tab-2", "tab-3"}) {
		t.Fatalf("listed %s", body)
	}
	if resp, body := f.do(t, "GET", "/terminals/tab-2", "key", ""); resp.StatusCode != 200 || !strings.Contains(body, `"id":"tab-2"`) {
		t.Fatalf("get %d %s", resp.StatusCode, body)
	}
	f.rt.mu.Lock()
	f.rt.ptys["tab-3"].Foreground = &svcv1.PtyProcess{Pid: 4242, Name: "sleep"}
	f.rt.mu.Unlock()
	if resp, body := f.do(t, "GET", "/terminals/tab-3", "key", ""); resp.StatusCode != 200 || !strings.Contains(body, `"foreground":{"pid":4242,"name":"sleep"}`) {
		t.Fatalf("get with a foreground process %d %s", resp.StatusCode, body)
	}
	if resp, _ := f.do(t, "DELETE", "/terminals/tab-2", "key", ""); resp.StatusCode != 204 {
		t.Fatalf("close %d", resp.StatusCode)
	}
	resp, body = f.do(t, "GET", "/terminals/tab-2", "key", "")
	expectError(t, resp, body, 404, "not_found")
	resp, body = f.do(t, "DELETE", "/terminals/tab-2", "key", "")
	expectError(t, resp, body, 404, "not_found")
	f.rt.mu.Lock()
	f.rt.err, f.rt.states[agent] = status.Error(codes.Unavailable, "not awake"), "sleeping"
	f.rt.mu.Unlock()
	resp, body = f.do(t, "GET", "/terminals", "key", "")
	if reason := expectError(t, resp, body, 503, "unavailable"); reason != "sleeping" {
		t.Fatalf("reason %q: %s", reason, body)
	}
}

func dial(t *testing.T, f *fixture, id string, opts *websocket.DialOptions) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.url, "http")+"/terminals/"+id+"/attach", opts)
}

func TestPtyAttach(t *testing.T) {
	f := start(t)
	if resp, body := f.do(t, "PUT", "/terminals/tab-1", "key", `{}`); resp.StatusCode != 200 {
		t.Fatalf("open %d %s", resp.StatusCode, body)
	}
	ws, resp, err := dial(t, f, "tab-1", &websocket.DialOptions{Subprotocols: []string{"paddock.terminal.v1", "bearer.sandbox"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if ws.Subprotocol() != "paddock.terminal.v1" || resp.Header.Get("Sec-WebSocket-Protocol") != "paddock.terminal.v1" {
		t.Fatalf("subprotocol %q", ws.Subprotocol())
	}
	ctx := context.Background()
	read := func() (websocket.MessageType, string) {
		t.Helper()
		typ, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return typ, string(b)
	}
	if typ, s := read(); typ != websocket.MessageBinary || s != "scrollback$ " {
		t.Fatalf("first frame %v %q", typ, s)
	}
	ws.Write(ctx, websocket.MessageText, []byte(`{"resize":{"cols":120,"rows":40}}`))
	ws.Write(ctx, websocket.MessageBinary, []byte("ls\n"))
	if typ, s := read(); typ != websocket.MessageBinary || s != "ls\n" {
		t.Fatalf("echo %v %q", typ, s)
	}
	f.rt.mu.Lock()
	resized := len(f.rt.resizes) == 1 && f.rt.resizes[0].GetCols() == 120 && f.rt.resizes[0].GetRows() == 40
	f.rt.mu.Unlock()
	if !resized {
		t.Fatalf("resizes %v", f.rt.resizes)
	}
	ws.Write(ctx, websocket.MessageBinary, []byte("exit\n"))
	if typ, s := read(); typ != websocket.MessageText || s != `{"exit":{"exitCode":0}}` {
		t.Fatalf("exit frame %v %q", typ, s)
	}
	if _, _, err := ws.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("close %v", err)
	}
}

func TestPtyAttachRefusals(t *testing.T) {
	f := start(t)
	f.do(t, "PUT", "/terminals/tab-1", "key", `{}`)
	for _, c := range []struct {
		name   string
		id     string
		opts   *websocket.DialOptions
		status int
	}{
		{"no subprotocol", "tab-1", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer key"}}}, 400},
		{"no credential", "tab-1", &websocket.DialOptions{Subprotocols: []string{"paddock.terminal.v1"}}, 401},
		{"no terminal grant", "tab-1", &websocket.DialOptions{Subprotocols: []string{"paddock.terminal.v1", "bearer.files"}}, 403},
		{"narrowed token", "tab-1", &websocket.DialOptions{Subprotocols: []string{"paddock.terminal.v1", "bearer.narrowed"}}, 403},
		{"unknown PTY", "tab-9", &websocket.DialOptions{Subprotocols: []string{"paddock.terminal.v1", "bearer.key"}}, 404},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, resp, err := dial(t, f, c.id, c.opts)
			if err == nil || resp == nil || resp.StatusCode != c.status {
				t.Fatalf("dial = %v, %v; want %d", resp, err, c.status)
			}
		})
	}
}

func TestWatch(t *testing.T) {
	f := start(t)
	f.rt.changes = []*svcv1.WatchChange{
		{Path: "/home/user/workspace/src/a.go", Kind: "modified"},
		{Path: "/home/user/workspace/b", Kind: "moved", To: proto.String("/home/user/workspace/c")},
	}
	open := func(query, cred string) (*http.Response, func()) {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "GET", f.url+"/file-watch"+query, nil)
		req.Header.Set("Authorization", "Bearer "+cred)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp, func() { cancel(); resp.Body.Close() }
	}
	resp, done := open("", "files")
	got := readSSE(t, resp.Body, 3)
	done()
	want := []string{`resync {}`, `change {"path":"/home/user/workspace/src/a.go","change":"modified","to":null}`,
		`change {"path":"/home/user/workspace/b","change":"moved","to":"/home/user/workspace/c"}`}
	if resp.StatusCode != 200 || !slices.Equal(got, want) {
		t.Fatalf("%d %q", resp.StatusCode, got)
	}
	resp, done = open("?path=/home/user/workspace/src", "key")
	got = readSSE(t, resp.Body, 2)
	done()
	if got[1] != `change {"path":"/home/user/workspace/src/a.go","change":"modified","to":null}` {
		t.Fatalf("absolute %q", got)
	}
	resp, done = open("", "key")
	sc := bufio.NewScanner(resp.Body)
	heartbeat := false
	for !heartbeat && sc.Scan() {
		heartbeat = strings.HasPrefix(sc.Text(), ": ")
	}
	done()
	if !heartbeat {
		t.Fatal("no heartbeat on a quiet watch")
	}
	f.rt.mu.Lock()
	watched := slices.Clone(f.rt.watched)
	f.rt.mu.Unlock()
	if !slices.Equal(watched, []string{"/home/user/workspace", "/home/user/workspace/src", "/home/user/workspace"}) {
		t.Fatalf("watched %v", watched)
	}
	r, body := f.do(t, "GET", "/file-watch", "sandbox", "")
	expectError(t, r, body, 403, "forbidden")
	r, body = f.do(t, "GET", "/file-watch?path=a/../b", "key", "")
	expectError(t, r, body, 400, "invalid_request")
	f.rt.mu.Lock()
	f.rt.err = status.Error(codes.NotFound, "deleted")
	f.rt.mu.Unlock()
	r, body = f.do(t, "GET", "/file-watch", "key", "")
	expectError(t, r, body, 404, "not_found")
}
