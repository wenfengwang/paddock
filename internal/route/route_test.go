// SPDX-License-Identifier: AGPL-3.0-only

package route_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

const schema = `
CREATE TABLE receipts (scope TEXT NOT NULL, idem_key TEXT NOT NULL, fingerprint TEXT NOT NULL, seed TEXT NOT NULL,
  status INTEGER, body BYTEA, held_until TIMESTAMPTZ, created_at TIMESTAMPTZ NOT NULL, PRIMARY KEY (scope, idem_key));
CREATE TABLE made (id TEXT PRIMARY KEY, name TEXT NOT NULL)`

type server struct {
	publicv1.UnimplementedEventsServer
	publicv1.UnimplementedFilesServer
	publicv1.UnimplementedProjectsServer
	publicv1.UnimplementedSandboxServer
	publicv1.UnimplementedTemplatesServer
	create func(ctx context.Context, c *route.Call, name string) error
	exec   func(ctx context.Context, in *publicv1.ExecRequest, send func(*publicv1.ExecFrame) error) error
	file   func(w io.Writer, offset, length int64) error
	// quiet is how long a stream of events says nothing at first.
	quiet time.Duration
}

func (s *server) CreateProject(ctx context.Context, in *publicv1.CreateProjectRequest) (*publicv1.Project, error) {
	c := route.Of(ctx)
	if _, err := c.Tx.Exec(ctx, `INSERT INTO made VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, c.Project, in.GetName()); err != nil {
		return nil, err
	}
	return &publicv1.Project{Id: c.Project, Name: in.GetName()}, s.create(ctx, c, in.GetName())
}

func (s *server) ListProjects(ctx context.Context, in *publicv1.ListProjectsRequest) (*publicv1.ProjectPage, error) {
	return &publicv1.ProjectPage{Data: make([]*publicv1.Project, in.GetLimit())}, nil
}

func (s *server) DeleteProject(context.Context, *publicv1.DeleteProjectRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}

func (s *server) CreateTemplateVersion(ctx context.Context, in *publicv1.CreateTemplateVersionRequest) (*publicv1.CreateVersionResponse, error) {
	_, err := route.Of(ctx).Tx.Exec(ctx, `INSERT INTO made VALUES ($1, $2)`, in.GetName(), string(in.GetBundle()))
	return &publicv1.CreateVersionResponse{}, err
}

func (s *server) Exec(in *publicv1.ExecAgentRequest, out grpc.ServerStreamingServer[publicv1.ExecFrame]) error {
	if err := out.SendHeader(nil); err != nil {
		return err
	}
	return s.exec(out.Context(), in.GetBody(), out.Send)
}

func (s *server) ReadFile(ctx context.Context, _ *publicv1.ReadFileRequest) (*httpbody.HttpBody, error) {
	return route.Of(ctx).Content("text/plain", 100_000, s.file)
}

func (s *server) WatchFiles(_ *publicv1.WatchRequest, out grpc.ServerStreamingServer[publicv1.WatchFrame]) error {
	if err := out.Send(&publicv1.WatchFrame{Frame: &publicv1.WatchFrame_Resync{Resync: &publicv1.WatchResync{}}}); err != nil {
		return err
	}
	<-out.Context().Done()
	return context.Cause(out.Context())
}

func (s *server) Stream(in *publicv1.StreamRequest, out grpc.ServerStreamingServer[publicv1.StreamFrame]) error {
	data := &corev1.EventData{Data: &corev1.EventData_AgentLifecycleDeleted{AgentLifecycleDeleted: &corev1.AgentLifecycleDeletedData{}}}
	const at = "2026-01-02T03:04:05.000Z"
	time.Sleep(s.quiet)
	next := &corev1.Event{Seq: in.GetAfter() + 1, Type: "agent.lifecycle.deleted", OccurredAt: at, RecordedAt: at,
		Actor: &corev1.Actor{Kind: "system"}, Data: data}
	if err := out.Send(&publicv1.StreamFrame{Frame: &publicv1.StreamFrame_Event{Event: next}}); err != nil {
		return err
	}
	return out.Send(&publicv1.StreamFrame{Frame: &publicv1.StreamFrame_Synced{Synced: &publicv1.StreamSynced{Seq: next.Seq}}})
}

type sessions struct {
	publicv1.UnimplementedSessionsServer
}

func (sessions) WatchSession(in *publicv1.WatchSessionRequest, out grpc.ServerStreamingServer[publicv1.SessionWatchFrame]) error {
	synced := &publicv1.SessionWatchFrameSynced{Cursor: in.GetSince()}
	return out.Send(&publicv1.SessionWatchFrame{Update: &publicv1.SessionWatchFrame_Synced{Synced: synced}})
}

type access struct{ now func() time.Time }

func (a access) Authenticate(_ context.Context, c *route.Call, h http.Header) error {
	id := strings.TrimPrefix(h.Get("Authorization"), "Bearer ")
	c.Actor = &corev1.Actor{Kind: "user", Id: &id}
	if id == "token" {
		c.Token = &signedtoken.Claims{Project: "prj_1", Agents: []string{"agt_1"}, Grants: []string{"files:read"},
			ExpiresAt: a.now().Add(2 * time.Second).Unix()}
	}
	return nil
}

func (a access) Authorize(_ context.Context, c *route.Call) error {
	if c.Token != nil {
		c.Project = "prj_1"
		return c.TokenReaches()
	}
	return nil
}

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

type fixture struct {
	*server
	t    *testing.T
	http http.Handler
	url  string
	log  *syncBuffer
	made func() int
	kept func() int
	// waiting is how many requests wait for the key of another one.
	waiting func() int
	sweep   func(context.Context) error
	ahead   time.Duration
	mu      sync.Mutex
}

func (f *fixture) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return time.Now().Add(f.ahead)
}

func (f *fixture) pass(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ahead += d
}

func start(t *testing.T) *fixture {
	t.Helper()
	db := pgtest.Pool(t)
	if _, err := db.Exec(t.Context(), schema); err != nil {
		t.Fatal(err)
	}
	f := &fixture{server: &server{create: func(context.Context, *route.Call, string) error { return nil }}, t: t, log: &syncBuffer{}}
	count := func(from string) func() int {
		return func() (n int) {
			if err := db.QueryRow(t.Context(), `SELECT count(*) FROM `+from).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	f.made, f.kept = count("made"), count("receipts")
	f.waiting = count(`pg_locks WHERE locktype = 'advisory' AND NOT granted
AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
	s := route.New(route.Options{DB: db, Receipts: "receipts", Access: access{f.now}, Now: f.now, Log: slog.New(slog.NewJSONHandler(f.log, nil))})
	publicv1.RegisterProjectsServer(s, f.server)
	publicv1.RegisterSandboxServer(s, f.server)
	publicv1.RegisterTemplatesServer(s, f.server)
	publicv1.RegisterEventsServer(s, f.server)
	publicv1.RegisterFilesServer(s, f.server)
	publicv1.RegisterSessionsServer(s, sessions{})
	f.sweep = s.Sweep
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	f.http, f.url = s, srv.URL
	return f
}

type answer struct {
	status    int
	body      string
	replayed  bool
	requestID string
}

func (f *fixture) do(ctx context.Context, method, path, credential, key, body string) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, method, f.url+path, strings.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return answer{status: res.StatusCode, body: string(b), replayed: res.Header.Get("Idempotent-Replayed") == "true", requestID: res.Header.Get("Request-Id")}, err
}

func (f *fixture) post(key, name string) answer {
	f.t.Helper()
	a, err := f.do(f.t.Context(), "POST", "/v1/projects", "key", key, `{"name":"`+name+`"}`)
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (a answer) want(t *testing.T, status int, replayed bool, holds string) {
	t.Helper()
	if a.status != status || a.replayed != replayed || !strings.Contains(a.body, holds) {
		t.Fatalf("got %d replayed=%v %s, want %d replayed=%v with %q", a.status, a.replayed, a.body, status, replayed, holds)
	}
}

func TestARetryGetsTheFirstAnswer(t *testing.T) {
	f := start(t)
	first := f.post("k", "a")
	first.want(t, 200, false, `"name":"a"`)
	f.post("k", "a").want(t, 200, true, first.body)
	f.post("k", "b").want(t, 409, false, "idempotency_key_reused")
	other, _ := f.do(t.Context(), "POST", "/v1/projects", "somebody else", "k", `{"name":"a"}`)
	other.want(t, 409, false, "idempotency_key_reused")
	f.post("", "a").want(t, 200, false, `"name":"a"`)
	if n := f.made(); n != 2 {
		t.Fatalf("%d were made, want 2", n)
	}
	f.pass(25 * time.Hour)
	f.post("k", "a").want(t, 200, false, `"name":"a"`)
	f.pass(23 * time.Hour)
	if err := f.sweep(t.Context()); err != nil || f.kept() != 1 {
		t.Fatalf("%d receipts after 23 hours, %v", f.kept(), err)
	}
	f.pass(time.Hour)
	if err := f.sweep(t.Context()); err != nil || f.kept() != 0 {
		t.Fatalf("%d receipts after a day, %v", f.kept(), err)
	}
}

func TestARefusalIsRememberedAndUndone(t *testing.T) {
	f := start(t)
	f.create = func(context.Context, *route.Call, string) error { return apierror.Invalid("name", "taken") }
	f.post("k", "a").want(t, 400, false, "taken")
	f.create = func(context.Context, *route.Call, string) error { return nil }
	f.post("k", "a").want(t, 400, true, "taken")
	broken, _ := f.do(t.Context(), "POST", "/v1/projects", "key", "j", `{"name":1}`)
	broken.want(t, 400, false, `"field":"name"`)
	if n := f.made(); n != 0 {
		t.Fatalf("a refused write made %d", n)
	}
}

func TestWhichRefusalsAreRemembered(t *testing.T) {
	f := start(t)
	for i, c := range []struct {
		err    error
		status int
		holds  string
		kept   bool
	}{
		{apierror.NotFound("no project"), 404, "not_found", true},
		{apierror.Conflict("behind", "read what changed"), 409, `"reason":"behind"`, true},
		{&apierror.Error{Status: 409, Code: "conflict", Transient: true}, 409, "conflict", false},
		{apierror.InProgress("another write has not finished"), 409, "request_in_progress", false},
		{apierror.Unauthenticated("expired_token"), 401, "expired_token", false},
		{apierror.Forbidden("not this project"), 403, "forbidden", false},
		{&apierror.Error{Status: 429, Code: "rate_limited"}, 429, "rate_limited", false},
		{apierror.Unavailable("no_space", "no space for the project"), 503, "no_space", false},
		{status.Error(codes.Unavailable, "dial tcp 10.0.0.7:8443: connection refused"), 503, "disconnected", false},
		{status.Error(codes.DeadlineExceeded, "context deadline exceeded"), 503, "disconnected", false},
		{status.Error(codes.Unimplemented, "unknown method GetDeploymentInstances"), 503, "disconnected", false},
		{fmt.Errorf("read the project: %w", context.DeadlineExceeded), 503, "disconnected", false},
		{apierror.Conflict("behind", "read what changed").GRPCStatus().Err(), 409, `"reason":"behind"`, true},
	} {
		key := fmt.Sprint("k", i)
		f.create = func(context.Context, *route.Call, string) error { return c.err }
		first := f.post(key, "a")
		first.want(t, c.status, false, c.holds)
		if strings.Contains(first.body, "10.0.0.7") {
			t.Errorf("the caller is told %s", first.body)
		}
		f.create = func(context.Context, *route.Call, string) error { return nil }
		if again := f.post(key, "a"); again.replayed != c.kept || !c.kept && again.status != 200 {
			t.Errorf("%v: sent again %d %s, replayed %v", c.err, again.status, again.body, again.replayed)
		}
	}
	if n := strings.Count(f.log.String(), "dial tcp 10.0.0.7:8443"); n != 1 {
		t.Errorf("want one line with the cause, got %d in\n%s", n, f.log)
	}
}

func TestABodyThatDoesNotArriveWholeLeavesNothing(t *testing.T) {
	f := start(t)
	send := func(path, mediaType, body string, most int) int {
		conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer key\r\nIdempotency-Key: k\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n%s",
			path, mediaType, len(body), body[:min(most, len(body))])
		_ = conn.(*net.TCPConn).CloseWrite()
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode
	}
	for i, c := range []struct{ path, mediaType, body string }{
		{"/v1/projects", "application/json", `{"name":"a"}`},
		{"/v1/projects/prj_1/templates/b/versions", "multipart/form-data; boundary=x", "--x\r\nContent-Disposition: form-data; name=\"bundle\"\r\n\r\nfiles\r\n--x--\r\n"},
	} {
		if status := send(c.path, c.mediaType, c.body, len(c.body)-8); status != 400 || f.kept() != i || f.made() != i {
			t.Fatalf("%s cut: %d, %d receipts, %d made", c.path, status, f.kept(), f.made())
		}
		if status := send(c.path, c.mediaType, c.body, len(c.body)); status != 200 || f.kept() != i+1 || f.made() != i+1 {
			t.Fatalf("%s whole: %d, %d receipts, %d made", c.path, status, f.kept(), f.made())
		}
	}
	f.post("l", strings.Repeat("a", 1<<20)).want(t, 413, false, "payload_too_large")
	lines := strings.Repeat(strings.Repeat("a", 1023)+"\n", 101<<10+1)
	form := httptest.NewRequest("POST", "/v1/projects/prj_1/templates/b/versions", strings.NewReader(lines))
	form.Header = http.Header{"Authorization": {"Bearer key"}, "Content-Type": {"multipart/form-data; boundary=x"}}
	w := httptest.NewRecorder()
	if f.http.ServeHTTP(w, form); w.Code != 413 {
		t.Fatalf("a form that is too long: %d %s", w.Code, w.Body)
	}
	f.post("l", "a").want(t, 200, false, `"name":"a"`)
}

func TestAnErrorIsNotRemembered(t *testing.T) {
	f := start(t)
	f.create = func(context.Context, *route.Call, string) error { return errors.New("the disk is on fire") }
	failed := f.post("k", "a")
	failed.want(t, 500, false, "internal")
	if strings.Contains(failed.body, "fire") {
		t.Fatalf("the cause is told: %s", failed.body)
	}
	if lines := strings.Count(f.log.String(), "the disk is on fire"); lines != 1 || !strings.Contains(f.log.String(), failed.requestID) {
		t.Fatalf("want one line with the cause and %s, got\n%s", failed.requestID, f.log)
	}
	f.create = func(context.Context, *route.Call, string) error { return nil }
	f.post("k", "a").want(t, 200, false, `"name":"a"`)
}

func TestTheKeyIsTakenWhileTheWriteIsOutside(t *testing.T) {
	f := start(t)
	inside, finish := make(chan string, 2), make(chan error)
	f.create = func(ctx context.Context, c *route.Call, _ string) error {
		return c.Outside(ctx, func() error { inside <- c.Project; return <-finish })
	}
	first := make(chan answer)
	go func() { first <- f.post("k", "a") }()
	id := <-inside
	f.post("k", "a").want(t, 409, false, "request_in_progress")
	f.post("k", "b").want(t, 409, false, "idempotency_key_reused")
	finish <- errors.New("the vendor is away")
	(<-first).want(t, 500, false, "internal")

	go func() { first <- f.post("k", "a") }()
	if again := <-inside; again != id {
		t.Fatalf("the retry makes %s, the first request made %s", again, id)
	}
	finish <- nil
	(<-first).want(t, 200, false, id)
	f.post("k", "a").want(t, 200, true, id)
	if n := f.made(); n != 1 {
		t.Fatalf("%d were made, want 1", n)
	}
}

func TestTwoRequestsWithOneKeyAreOneWrite(t *testing.T) {
	f := start(t)
	inside, finish := make(chan struct{}, 2), make(chan struct{})
	f.create = func(context.Context, *route.Call, string) error { inside <- struct{}{}; <-finish; return nil }
	answers := make(chan answer, 2)
	go func() { answers <- f.post("k", "a") }()
	<-inside
	go func() { answers <- f.post("k", "a") }()
	for f.waiting() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	close(finish)
	first, second := <-answers, <-answers
	if first.status != 200 || first.body != second.body || first.replayed == second.replayed || f.made() != 1 {
		t.Fatalf("the two get %+v and %+v, %d were made", first, second, f.made())
	}
}

func TestAWriteThatWasCutIsTakenOver(t *testing.T) {
	f := start(t)
	inside := make(chan string, 1)
	f.create = func(ctx context.Context, c *route.Call, _ string) error {
		return c.Outside(ctx, func() error { inside <- c.Project; panic(http.ErrAbortHandler) })
	}
	if a, err := f.do(t.Context(), "POST", "/v1/projects", "key", "k", `{"name":"a"}`); err == nil {
		t.Fatalf("the cut request was answered: %+v", a)
	}
	id := <-inside
	f.create = func(context.Context, *route.Call, string) error { return nil }
	f.post("k", "a").want(t, 409, false, "request_in_progress")
	f.pass(2 * time.Minute)
	f.post("k", "a").want(t, 200, false, id)
}

func TestAWriteOutlivesItsCaller(t *testing.T) {
	f := start(t)
	inside, finish := make(chan struct{}), make(chan struct{})
	f.create = func(ctx context.Context, _ *route.Call, _ string) error {
		close(inside)
		<-finish
		return ctx.Err()
	}
	ctx, leave := context.WithCancel(t.Context())
	left := make(chan struct{})
	go func() {
		defer close(left)
		_, _ = f.do(ctx, "POST", "/v1/projects", "key", "k", `{"name":"a"}`)
	}()
	<-inside
	leave()
	<-left
	close(finish)
	for f.made() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	f.create = nil
	f.post("k", "a").want(t, 200, true, `"name":"a"`)
}

func TestWhatARequestCarriesIsChecked(t *testing.T) {
	f := start(t)
	for _, c := range []struct {
		method, path, credential, key, body string
		status                              int
		holds                               string
	}{
		{"GET", "/v1/projects", "key", "", "", 200, `"data":[` + strings.Repeat(",{", 49)[1:2]},
		{"GET", "/v1/projects?limit=201", "key", "", "", 400, `"field":"limit"`},
		{"GET", "/v1/projects?limit=x", "key", "", "", 400, `"field":"limit"`},
		{"GET", "/v1/projects?limit=", "key", "", "", 200, `"data"`},
		{"GET", "/v1/projects?lmit=2", "key", "", "", 400, `"field":"lmit"`},
		{"POST", "/v1/projects", "key", "", "", 400, `"field":"body"`},
		{"POST", "/v1/projects", "key", "", `{"name":"a","colour":"b"}`, 400, `"field":"colour"`},
		{"POST", "/v1/projects", "key", "", `{"name":"` + strings.Repeat("a", 1<<20) + `"}`, 413, "payload_too_large"},
		{"POST", "/v1/projects", "key", strings.Repeat("k", 255), `{"name":"a"}`, 200, ""},
		{"POST", "/v1/projects", "key", strings.Repeat("k", 256), `{"name":"a"}`, 400, `"field":"Idempotency-Key"`},
		{"POST", "/v1/projects", "key", "tab\there", `{"name":"a"}`, 400, `"field":"Idempotency-Key"`},
		{"POST", "/v1/projects", "key", "é", `{"name":"a"}`, 400, `"field":"Idempotency-Key"`},
		{"DELETE", "/v1/projects/prj_1", "key", "", "", 204, ""},
		{"GET", "/v1/agents/agt_2/file-watch", "token", "", "", 404, "no agent agt_2"},
		{"GET", "/v1/agents/agt_1/terminals", "token", "", "", 403, "the terminal grant"},
		{"GET", "/v1/nothing", "key", "", "", 404, "no route GET /v1/nothing"},
	} {
		a, err := f.do(t.Context(), c.method, c.path, c.credential, c.key, c.body)
		if err != nil {
			t.Fatal(err)
		}
		if a.status != c.status || !strings.Contains(a.body, c.holds) || a.requestID == "" {
			t.Errorf("%s %s as %s: %d %s", c.method, c.path, c.credential, a.status, a.body)
		}
	}
}

func TestAPathLeadsToNoOtherRoute(t *testing.T) {
	f := start(t)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for method, paths := range map[string][]string{
		"GET": {"/v1/projects/.", "/v1/projects/..", "/v1/./projects", "/v1//projects", "//v1/projects", "/v1/%2e/projects",
			"/v1/agents/%2E%2e/file-watch", "/v1/agents//file-watch", "/v1/agents/agt_1/files/a/../b", "/v1/agents/agt_1/files//"},
		"POST":   {"/v1/projects/.", "/v1/agents/../projects", "/v1/projects//"},
		"PUT":    {"/v1/agents/agt_1/files/a//b", "/v1/agents/agt_1/files/%2e%2e", "/v1/agents/agt_1/files"},
		"DELETE": {"/v1/projects/prj_1/x/..", "/v1/projects/prj_1/.", "/v1/projects//prj_1", "/v1/agents/agt_1/files"},
	} {
		for _, path := range paths {
			req, err := http.NewRequestWithContext(t.Context(), method, f.url+path, strings.NewReader(`{"name":"a"}`))
			if err != nil {
				t.Fatal(err)
			}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != 404 || !strings.Contains(string(b), `"code":"not_found"`) || res.Header.Get("Request-Id") == "" {
				t.Errorf("%s %s: %d %v %s", method, path, res.StatusCode, res.Header, b)
			}
		}
	}
	f.file = func(w io.Writer, _, length int64) error {
		_, err := w.Write(make([]byte, length))
		return err
	}
	a, err := f.do(t.Context(), "GET", "/v1/agents/agt_1/files/%2Fa%2F..%2Fb", "key", "", "")
	if err != nil {
		t.Fatal(err)
	}
	a.want(t, 200, false, "\x00")
}

func TestAStreamBeatsAndEndsWithItsToken(t *testing.T) {
	defer func(d time.Duration) { route.Heartbeat = d }(route.Heartbeat)
	route.Heartbeat = 20 * time.Millisecond
	f := start(t)
	ctx, leave := context.WithTimeout(t.Context(), time.Minute)
	defer leave()
	a, err := f.do(ctx, "GET", "/v1/agents/agt_1/file-watch", "token", "", "")
	if err != nil {
		t.Fatal(err)
	}
	a.want(t, 200, false, "event: resync\ndata: {}\n\n: keepalive\n\n")
}

func TestAStreamMayBeginAfterItsFirstBeat(t *testing.T) {
	defer func(d time.Duration) { route.Heartbeat = d }(route.Heartbeat)
	route.Heartbeat = time.Millisecond
	f := start(t)
	f.quiet = 50 * time.Millisecond
	w, ended := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(ended)
		f.http.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/v1/agents/agt_1/stream", nil))
	}()
	select {
	case <-ended:
	case <-time.After(time.Minute):
		t.Fatal("the stream did not begin")
	}
	if body := w.Body.String(); w.Code != 200 || !strings.HasPrefix(body, "event: event\n") || !strings.Contains(body, "event: synced\n") {
		t.Fatalf("got %d %s", w.Code, body)
	}
}

func TestAStreamGoesOnFromTheLastFrame(t *testing.T) {
	f := start(t)
	for _, c := range []struct{ path, last, body string }{
		{"/v1/agents/agt_1/stream?after=3", "", "event: event\nid: 4\ndata: {"},
		{"/v1/agents/agt_1/stream?after=3", "7", "event: event\nid: 8\ndata: {"},
		{"/v1/agents/agt_1/stream", "7", "\n\nevent: synced\ndata: {\"seq\":8}\n\n"},
		{"/v1/sessions/ses_1/watch?since=a", "", "event: synced\nid: a\ndata: {\"kind\":\"synced\",\"cursor\":\"a\"}\n\n"},
		{"/v1/sessions/ses_1/watch?since=a", "b", "event: synced\nid: b\ndata: {\"kind\":\"synced\",\"cursor\":\"b\"}\n\n"},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", f.url+c.path, nil)
		req.Header.Set("Last-Event-ID", c.last)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		if res.Body.Close(); !strings.Contains(string(b), c.body) {
			t.Errorf("%s after %q: %d %s", c.path, c.last, res.StatusCode, b)
		}
	}
}

func TestChunksEndWithTheirError(t *testing.T) {
	pieces, lost, asked := []string{"ab", "", "c"}, errors.New("lost"), 0
	got, err := io.ReadAll(route.Chunks(func() ([]byte, error) {
		asked++
		if asked <= len(pieces) {
			return []byte(pieces[asked-1]), nil
		}
		if asked > len(pieces)+1 {
			t.Fatal("asked again after the error")
		}
		return nil, lost
	}))
	if string(got) != "abc" || !errors.Is(err, lost) {
		t.Fatalf("read %q, %v", got, err)
	}
}

func TestAFileThatCannotBeReadIsAnErrorOrBreaksOff(t *testing.T) {
	f := start(t)
	file := strings.Repeat("0123456789", 10_000)
	gone := apierror.NotFound("the file is gone")
	for _, c := range []struct {
		name, ranged string
		sent         int64 // how much is read before err
		err          error
		status       int
		contentRange string
		body         string
	}{
		{"whole", "", 100_000, nil, 200, "", file},
		{"a range", "bytes=2-4", 100_000, nil, 206, "bytes 2-4/100000", "234"},
		{"a range outside the file", "bytes=100000-", 100_000, nil, 416, "bytes */100000", "range_not_satisfiable"},
		{"an error before the first byte", "", 0, gone, 404, "", "the file is gone"},
		{"an error in a range before its first byte", "bytes=2-4", 0, gone, 404, "", "the file is gone"},
		{"an error after some bytes", "", 50_000, gone, 200, "", "0123"},
	} {
		f.file = func(w io.Writer, offset, length int64) error {
			if n := min(length, c.sent); n > 0 {
				_, _ = io.WriteString(w, file[offset:offset+n])
			}
			return c.err
		}
		req, _ := http.NewRequestWithContext(t.Context(), "GET", f.url+"/v1/agents/agt_1/files/a", nil)
		req.Header.Set("Range", c.ranged)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		b, err := io.ReadAll(res.Body)
		res.Body.Close()
		if cut := c.err != nil && c.sent > 0; errors.Is(err, io.ErrUnexpectedEOF) != cut || !strings.Contains(string(b), c.body) ||
			res.StatusCode != c.status || res.Header.Get("Content-Range") != c.contentRange {
			t.Errorf("%s: %d %v, %d bytes, %v", c.name, res.StatusCode, res.Header, len(b), err)
		}
	}
}

func TestACommandIsAnsweredAtOnceAndEndsWithItsConnection(t *testing.T) {
	defer func(d time.Duration) { route.Heartbeat = d }(route.Heartbeat)
	route.Heartbeat = time.Hour
	f := start(t)
	for coding, open := range map[string]func(io.Reader) (io.Reader, error){
		"":     func(r io.Reader) (io.Reader, error) { return r, nil },
		"gzip": func(r io.Reader) (io.Reader, error) { return gzip.NewReader(r) },
	} {
		beat, ended := make(chan struct{}), make(chan struct{})
		f.exec = func(ctx context.Context, _ *publicv1.ExecRequest, send func(*publicv1.ExecFrame) error) error {
			defer close(ended)
			<-beat
			if err := send(&publicv1.ExecFrame{Frame: &publicv1.ExecFrame_Stdout{Stdout: &publicv1.ExecOutput{Data: "done"}}}); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
		ctx, leave := context.WithTimeout(t.Context(), time.Minute)
		defer leave()
		req, _ := http.NewRequestWithContext(ctx, "POST", f.url+"/v1/agents/agt_1/exec", strings.NewReader(`{"command":["x"]}`))
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Accept-Encoding", coding)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.Header.Get("Content-Type") != "text/event-stream" || res.Header.Get("Content-Encoding") != coding {
			t.Fatalf("%d %v", res.StatusCode, res.Header)
		}
		close(beat)
		plain, err := open(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		const frame = "event: stdout\ndata: {\"data\":\"done\"}\n\n"
		b := make([]byte, len(frame))
		if _, err := io.ReadFull(plain, b); err != nil || string(b) != frame {
			t.Fatalf("%q, %v", b, err)
		}
		leave()
		<-ended
		res.Body.Close()
	}
}
