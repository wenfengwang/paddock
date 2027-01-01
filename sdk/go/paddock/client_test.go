// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func newTestClient(t *testing.T, h http.Handler, opts Options) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	opts.BaseURL = srv.URL
	if opts.Credential == "" && opts.CredentialFunc == nil {
		opts.Credential = "cred_test"
	}
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	c.t.backoff = func(int, time.Duration) time.Duration { return time.Millisecond }
	return c
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code string) {
	retryable := code == "internal" || code == "unavailable" || code == "rate_limited"
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": code, "retryable": retryable, "details": map[string]any{}}})
}

func writeConflict(w http.ResponseWriter, reason string, retryable bool) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "conflict", "reason": reason, "message": reason, "retryable": retryable, "details": map[string]any{}}})
}

var idPattern = regexp.MustCompile(`^msg_[0-9a-hjkmnp-tv-z]{26}$`)

func TestTheWaitsBetweenAttempts(t *testing.T) {
	for _, limit := range []time.Duration{requestBackoffCap, streamBackoffCap} {
		for attempt := range 100 {
			longest := min(time.Second<<min(attempt, 10), limit)
			if d := backoff(attempt, limit); d < 500*time.Millisecond || d < longest/2 || d > longest {
				t.Errorf("the wait after attempt %d is %v, want half of %v to all of it", attempt, d, longest)
			}
		}
	}
}

func TestNewIDs(t *testing.T) {
	a, b := NewMessageID(), NewMessageID()
	if !idPattern.MatchString(a) || a == b {
		t.Fatalf("ids %s %s", a, b)
	}
	if id := NewAgentID(); !strings.HasPrefix(id, "agt_") || len(id) != 30 {
		t.Fatalf("agent id %s", id)
	}
	if got := ulid(time.UnixMilli(0x0123456789ab))[:10]; got != "014d2pf2db" {
		t.Errorf("time part %s", got)
	}
}

func TestASendIsRetriedWithOneMessageIDAndNoKey(t *testing.T) {
	var mu sync.Mutex
	var keys, ids []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sessions/ses_1/messages" || r.Method != http.MethodPost {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		var body SendRequest
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		ids = append(ids, *body.Message.MessageID)
		n := len(keys)
		mu.Unlock()
		switch n {
		case 1:
			writeError(w, http.StatusBadGateway, "internal")
		case 2:
			w.Header().Set("Retry-After", "0")
			writeConflict(w, "request_in_progress", true)
		default:
			writeJSON(w, 200, SendReceipt{MessageID: *body.Message.MessageID, SessionID: "ses_1"})
		}
	}), Options{})
	r, err := c.Session("ses_1").Send(context.Background(), SessionMessage{Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 3 || keys[0] != "" || keys[1] != "" || keys[2] != "" {
		t.Errorf("keys %q", keys)
	}
	if !idPattern.MatchString(ids[0]) || ids[0] != ids[1] || ids[1] != ids[2] || r.MessageID != ids[0] {
		t.Errorf("message ids %q, receipt %+v", ids, r)
	}
}

func TestEveryWriteIsRetriedButTokensAndExec(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := r.Method + " " + r.URL.EscapedPath()
		mu.Lock()
		calls[route]++
		n := calls[route]
		mu.Unlock()
		if n == 1 {
			writeError(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		if r.Method == http.MethodDelete || strings.HasSuffix(r.URL.Path, "/recreate") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, 200, map[string]any{})
	}), Options{})
	ctx := context.Background()
	prj, agt, ses := c.Project("prj_1"), c.Agent("agt_1"), c.Session("ses_1")
	prj.Agents.Create(ctx, CreateAgentRequest{})
	prj.ModelProviders.Create(ctx, CreateModelProviderRequest{Name: "p"})
	prj.SandboxProviders.Update(ctx, "sbp_1", UpdateSandboxProviderRequest{})
	c.Projects.Create(ctx, CreateProjectRequest{Name: "p"})
	c.Project("prj_2").Delete(ctx)
	agt.Update(ctx, UpdateAgentRequest{Metadata: Set(map[string]any{"a": 1})})
	agt.RecreateSandbox(ctx)
	agt.Files.Write(ctx, "notes.txt", strings.NewReader("hi"))
	agt.Sessions.Create(ctx, CreateSessionRequest{Message: &SessionMessage{Text: "hi"}})
	ses.Config.Update(ctx, ConfigPatch{Model: Set("m")})
	ses.Send(ctx, SessionMessage{Text: "hi"})
	ses.Stop(ctx, StopRequest{})
	ses.Compact(ctx, ControlRequest{})
	ses.Answer(ctx, "evt_1", AnswerRequest{Dismiss: Ptr(true)})
	ses.Delete(ctx)
	prj.Tokens.Create(ctx, CreateClientTokenRequest{Agents: []string{"agt_1"}, TTLSeconds: Ptr(int64(60))})
	agt.Exec.Run(ctx, ExecRequest{Command: []string{"true"}})
	if len(calls) != 17 {
		t.Fatalf("routes %v", calls)
	}
	for route, n := range calls {
		once := route == "POST /v1/projects/prj_1/tokens" || route == "POST /v1/agents/agt_1/exec"
		if once != (n == 1) || !once && n != 2 {
			t.Errorf("%s: %d calls", route, n)
		}
	}
}

func TestMessageWritesCarryNoKey(t *testing.T) {
	seen := map[string]string{}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen[r.URL.Path] = r.Header.Get("Idempotency-Key")
		writeJSON(w, 200, map[string]any{})
	}), Options{})
	ctx := context.Background()
	ses := c.Session("ses_1")
	ses.Send(ctx, SessionMessage{Text: "hi"}, WithAuthor(Author{ID: "u1"}))
	ses.Stop(ctx, StopRequest{})
	ses.Compact(ctx, ControlRequest{})
	ses.Answer(ctx, "evt_1", AnswerRequest{Dismiss: Ptr(true)})
	c.Agent("agt_1").Sessions.Create(ctx, CreateSessionRequest{Message: &SessionMessage{Text: "hi"}})
	for _, p := range []string{"/v1/sessions/ses_1/messages", "/v1/sessions/ses_1/stop", "/v1/sessions/ses_1/compact", "/v1/sessions/ses_1/questions/evt_1/answer", "/v1/agents/agt_1/sessions"} {
		if key, ok := seen[p]; !ok || key != "" {
			t.Errorf("%s: key %q (sent %v)", p, key, ok)
		}
	}
	if _, err := c.Agent("agt_2").Sessions.Create(ctx, CreateSessionRequest{Message: &SessionMessage{Text: "hi"}}, WithIdempotencyKey("k")); err == nil {
		t.Error("a create with a message took an idempotency key")
	}
	if _, ok := seen["/v1/agents/agt_2/sessions"]; ok {
		t.Error("a create with a message and a key was sent")
	}
	c.Agent("agt_3").Sessions.Create(ctx, CreateSessionRequest{Harness: Ptr("pi")}, WithIdempotencyKey("k-create"))
	if key := seen["/v1/agents/agt_3/sessions"]; key != "k-create" {
		t.Errorf("a create without a message sent key %q", key)
	}
}

func TestCompactGetsAMessageID(t *testing.T) {
	var path string
	var body ControlRequest
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		json.NewDecoder(r.Body).Decode(&body)
		writeJSON(w, 200, SendReceipt{})
	}), Options{})
	if _, err := c.Session("ses_1").Compact(context.Background(), ControlRequest{}); err != nil {
		t.Fatal(err)
	}
	if path != "/v1/sessions/ses_1/compact" || body.MessageID == nil || !strings.HasPrefix(*body.MessageID, "msg_") {
		t.Errorf("POST %s %+v", path, body)
	}
}

func TestTwoStopsHaveTwoMessageIDs(t *testing.T) {
	var ids []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body StopRequest
		json.NewDecoder(r.Body).Decode(&body)
		ids = append(ids, *body.MessageID)
		writeJSON(w, 200, SendReceipt{})
	}), Options{})
	for range 2 {
		if _, err := c.Session("ses_1").Stop(context.Background(), StopRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	if ids[0] == ids[1] {
		t.Errorf("one message id for two stops: %q", ids)
	}
}

func TestStopTargets(t *testing.T) {
	var paths, ids []string
	var targets []StopTarget
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body StopRequest
		json.NewDecoder(r.Body).Decode(&body)
		paths = append(paths, r.Method+" "+r.URL.EscapedPath())
		ids = append(ids, *body.MessageID)
		targets = append(targets, *body.Target)
		writeJSON(w, 200, SendReceipt{MessageID: *body.MessageID, SessionID: "ses_1"})
	}), Options{})
	ctx := context.Background()
	if _, err := c.Session("ses_1").Stop(ctx, StopRequest{Target: &StopTarget{ThreadID: Ptr("thr/a")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Session("ses_1").Stop(ctx, StopRequest{MessageID: Ptr("msg_01jexample00000000000000000"), Target: &StopTarget{TaskID: Ptr("bg1")}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"POST /v1/sessions/ses_1/stop", "POST /v1/sessions/ses_1/stop"}
	if !slices.Equal(paths, want) {
		t.Errorf("paths %q, want %q", paths, want)
	}
	if *targets[0].ThreadID != "thr/a" || targets[0].TaskID != nil || *targets[1].TaskID != "bg1" || targets[1].ThreadID != nil {
		t.Errorf("targets %+v", targets)
	}
	if !idPattern.MatchString(ids[0]) || ids[1] != "msg_01jexample00000000000000000" {
		t.Errorf("ids %q", ids)
	}
}

func TestEveryWriteCarriesAKeyAndReadsNone(t *testing.T) {
	seen := map[string]string{}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen[r.Method+" "+r.URL.EscapedPath()] = r.Header.Get("Idempotency-Key")
		if r.Method == http.MethodDelete || strings.HasSuffix(r.URL.Path, "/recreate") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, 200, map[string]any{})
	}), Options{})
	ctx := context.Background()
	prj, agt := c.Project("prj_1"), c.Agent("agt_1")
	agt.Get(ctx)
	prj.Agents.ListPage(ctx, AgentListOptions{})
	prj.Agents.Create(ctx, CreateAgentRequest{})
	prj.ModelProviders.Create(ctx, CreateModelProviderRequest{Name: "p"})
	prj.ModelProviders.Update(ctx, "p", UpdateModelProviderRequest{})
	prj.ModelProviders.Test(ctx, "p", TestProviderRequest{})
	prj.ModelProviders.Delete(ctx, "p")
	prj.SandboxProviders.Create(ctx, CreateSandboxProviderRequest{Kind: CreateSandboxProviderRequestKindE2b})
	prj.SandboxProviders.Update(ctx, "sbp_1", UpdateSandboxProviderRequest{})
	prj.SandboxProviders.Delete(ctx, "sbp_1")
	c.Projects.Create(ctx, CreateProjectRequest{Name: "p"})
	c.Project("prj_2").Delete(ctx)
	agt.Update(ctx, UpdateAgentRequest{Metadata: Set(map[string]any{"a": 1})})
	agt.Delete(ctx)
	agt.RecreateSandbox(ctx)
	c.Session("ses_1").Config.Update(ctx, ConfigPatch{Model: Set("m")})
	agt.Files.Write(ctx, "/etc/motd", strings.NewReader("hi"))
	agt.Files.Write(ctx, "./a//b c", strings.NewReader("hi"))
	prj.Tokens.Create(ctx, CreateClientTokenRequest{Agents: []string{"agt_1"}, TTLSeconds: Ptr(int64(60))})
	for route, key := range seen {
		read := strings.HasPrefix(route, "GET ") || route == "POST /v1/projects/prj_1/tokens"
		if read != (key == "") {
			t.Errorf("%s: key %q", route, key)
		}
	}
	if _, ok := seen["PUT /v1/agents/agt_1/files/%2Fetc/motd"]; !ok {
		t.Errorf("an absolute file path is not escaped: %v", seen)
	}
	if _, ok := seen["PUT /v1/agents/agt_1/files/a/b%20c"]; !ok {
		t.Errorf("a file path is not the one of a route: %v", seen)
	}
}

func TestAnExecIsNotRetried(t *testing.T) {
	calls := 0
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeError(w, http.StatusServiceUnavailable, "unavailable")
	}), Options{})
	_, err := c.Agent("agt_1").Exec.Run(context.Background(), ExecRequest{Command: []string{"true"}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != ErrorCodeUnavailable || calls != 1 {
		t.Fatalf("err %v after %d calls", err, calls)
	}
}

func TestAReadGivesUpOnA503AfterMaxRetries(t *testing.T) {
	calls := 0
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeError(w, http.StatusServiceUnavailable, "unavailable")
	}), Options{})
	_, err := c.Session("ses_1").Get(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != ErrorCodeUnavailable || calls != 3 {
		t.Fatalf("err %v after %d calls", err, calls)
	}
}

func TestAPIError(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Request-Id", "req_1")
		writeJSON(w, 409, map[string]any{"error": map[string]any{"code": "conflict", "reason": "sandbox_provider_in_use", "message": "in use",
			"retryable": false, "retryAfterMs": nil, "details": map[string]any{"agentId": "agt_9"}}})
	}), Options{})
	_, err := c.Agent("agt_1").Sessions.Create(context.Background(), CreateSessionRequest{ExternalID: Ptr("k")})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Code != ErrorCodeConflict || apiErr.Reason != "sandbox_provider_in_use" ||
		apiErr.Retryable || apiErr.Details.AgentID == nil || *apiErr.Details.AgentID != "agt_9" || apiErr.RequestID != "req_1" {
		t.Fatalf("err %#v", err)
	}
}

func TestListFollowsCursors(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("cursor") {
		case "":
			writeJSON(w, 200, AgentPage{Data: []Agent{{ID: "agt_1"}, {ID: "agt_2"}}, NextCursor: Ptr(Cursor("c2"))})
		case "c2":
			writeJSON(w, 200, AgentPage{Data: []Agent{{ID: "agt_3"}}})
		}
	}), Options{})
	var got []string
	for a, err := range c.Project("prj_1").Agents.List(context.Background(), AgentListOptions{ListOptions: ListOptions{Limit: 2}}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, a.ID)
	}
	if strings.Join(got, ",") != "agt_1,agt_2,agt_3" {
		t.Errorf("got %v", got)
	}
}

func TestCollectReadsEveryPage(t *testing.T) {
	pages := map[string]AgentPage{
		"":   {Data: []Agent{{ID: "agt_1"}, {ID: "agt_2"}}, NextCursor: Ptr(Cursor("c2"))},
		"c2": {Data: []Agent{{ID: "agt_3"}, {ID: "agt_4"}}, NextCursor: Ptr(Cursor("c3"))},
		"c3": {Data: []Agent{{ID: "agt_5"}}},
	}
	var requests int
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		writeJSON(w, 200, pages[r.URL.Query().Get("cursor")])
	}), Options{})
	agents, err := Collect(c.Project("prj_1").Agents.List(context.Background(), AgentListOptions{ListOptions: ListOptions{Limit: 2}}))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range agents {
		got = append(got, a.ID)
	}
	if strings.Join(got, ",") != "agt_1,agt_2,agt_3,agt_4,agt_5" || requests != 3 {
		t.Errorf("got %v in %d requests", got, requests)
	}
}

func TestCollectReturnsTheError(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			writeJSON(w, 200, AgentPage{Data: []Agent{{ID: "agt_1"}}, NextCursor: Ptr(Cursor("c2"))})
			return
		}
		writeJSON(w, 404, map[string]any{"error": map[string]any{"code": "not_found", "message": "gone"}})
	}), Options{MaxRetries: Ptr(0)})
	agents, err := Collect(c.Project("prj_1").Agents.List(context.Background(), AgentListOptions{}))
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 404 || agents != nil {
		t.Fatalf("agents %v err %v", agents, err)
	}
}

type fakeLog struct {
	events  []Event
	queries []string
}

func newFakeLog(n int) *fakeLog {
	l := &fakeLog{}
	for i := 1; i <= n; i++ {
		l.events = append(l.events, Event{ID: fmt.Sprintf("evt_%d", i), Seq: int64(i), Type: EventTypeMessageQueued, AgentID: "agt_1", Data: json.RawMessage(`{}`)})
	}
	return l
}

func (l *fakeLog) page(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	l.queries = append(l.queries, r.URL.RawQuery)
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit == 0 {
		limit = 100
	}
	after, before := q.Get("after"), q.Get("before")
	if c := q.Get("cursor"); c != "" {
		if after != "" || before != "" {
			writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		dir, seq, _ := strings.Cut(strings.TrimPrefix(c, "evc:"), ":")
		if dir == "b" {
			before = seq
		} else {
			after = seq
		}
	}
	var out EventPage
	if before != "" {
		at := int64(len(l.events)) + 1
		if before != "head" {
			at, _ = strconv.ParseInt(before, 10, 64)
		}
		start := max(int(at)-1-limit, 0)
		out.Data = l.events[start : at-1]
		if start > 0 {
			out.NextCursor = Ptr(Cursor("evc:b:" + strconv.FormatInt(out.Data[0].Seq, 10)))
		}
	} else {
		n, _ := strconv.Atoi(after)
		end := min(n+limit, len(l.events))
		out.Data = l.events[n:end]
		if end < len(l.events) {
			out.NextCursor = Ptr(Cursor("evc:f:" + strconv.Itoa(end)))
		}
	}
	writeJSON(w, 200, out)
}

func seqs(t *testing.T, events func(func(Event, error) bool)) []int64 {
	t.Helper()
	var out []int64
	for e, err := range events {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e.Seq)
	}
	return out
}

func TestEventListForwardAndBackward(t *testing.T) {
	l := newFakeLog(7)
	c := newTestClient(t, http.HandlerFunc(l.page), Options{})
	ctx := context.Background()
	events := c.Agent("agt_1").Events
	if got := seqs(t, events.List(ctx, EventListOptions{After: 1, Limit: 3})); !reflect.DeepEqual(got, []int64{2, 3, 4, 5, 6, 7}) {
		t.Errorf("forward %v", got)
	}
	if got := seqs(t, events.List(ctx, EventListOptions{Backward: true, Limit: 3})); !reflect.DeepEqual(got, []int64{5, 6, 7, 2, 3, 4, 1}) {
		t.Errorf("backward %v", got)
	}
	if got := seqs(t, events.List(ctx, EventListOptions{Backward: true, Before: 3, Limit: 5})); !reflect.DeepEqual(got, []int64{1, 2}) {
		t.Errorf("backward from 3 %v", got)
	}
	l.queries = nil
	if got := seqs(t, events.List(ctx, EventListOptions{Types: []EventType{EventTypeMessageQueued}, After: 2, Limit: 2})); !reflect.DeepEqual(got, []int64{3, 4, 5, 6, 7}) {
		t.Errorf("forward from 2 %v", got)
	}
	want := []string{"after=2&limit=2&types=message.queued", "cursor=evc%3Af%3A4&limit=2&types=message.queued", "cursor=evc%3Af%3A6&limit=2&types=message.queued"}
	if !reflect.DeepEqual(l.queries, want) {
		t.Errorf("queries %q", l.queries)
	}
}

type sseServer struct {
	mu    sync.Mutex
	conns []http.Header
	query []string
	paths []string
	plays []func(w io.Writer, f http.Flusher)
}

func (s *sseServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	n := len(s.conns)
	s.conns = append(s.conns, r.Header.Clone())
	s.query = append(s.query, r.URL.RawQuery)
	s.paths = append(s.paths, r.URL.Path)
	s.mu.Unlock()
	if n >= len(s.plays) {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	f := w.(http.Flusher)
	s.plays[n](w, f)
	f.Flush()
}

func frame(w io.Writer, event string, id int64, data string) {
	if id > 0 {
		fmt.Fprintf(w, "event: %s\nid: %d\ndata: %s\n\n", event, id, data)
		return
	}
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
}

func stored(seq int64, typ EventType) string {
	b, _ := json.Marshal(Event{ID: fmt.Sprintf("evt_%d", seq), Seq: seq, Type: typ, AgentID: "agt_1", Data: json.RawMessage(`{}`)})
	return string(b)
}

func TestStreamResumesFromItsSeqWithAFreshToken(t *testing.T) {
	s := &sseServer{plays: []func(io.Writer, http.Flusher){
		func(w io.Writer, _ http.Flusher) {
			frame(w, "event", 1, stored(1, EventTypeSessionLifecycleCreated))
			frame(w, "event", 2, stored(2, EventTypeMessageQueued))
		},
		func(w io.Writer, _ http.Flusher) {
			frame(w, "event", 2, stored(2, EventTypeMessageQueued))
			frame(w, "event", 3, stored(3, EventTypeSessionTurnStarted))
			frame(w, "synced", 0, `{"seq":3}`)
			frame(w, "live", 0, `{"type":"message.partial","agentId":"agt_1","sessionId":"ses_1","threadId":null,"turnId":null,"actor":{"kind":"agent","id":null,"name":null},"cause":null,"occurredAt":"","recordedAt":"","data":{}}`)
		},
		func(w io.Writer, _ http.Flusher) {
			frame(w, "synced", 0, `{"seq":3}`)
			frame(w, "event", 4, stored(4, EventTypeSessionTurnEnded))
			frame(w, "end", 0, `{"reason":"deleted"}`)
		},
	}}
	var mu sync.Mutex
	tokens := 0
	c := newTestClient(t, s, Options{CredentialFunc: func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		tokens++
		return fmt.Sprintf("tok_%d", tokens), nil
	}})
	c.t.streamStable = 0
	var got []string
	for f, err := range c.Session("ses_1").Events.Stream(context.Background(), StreamOptions{Types: []EventType{EventTypeMessageQueued, EventTypeSessionTurnStarted}}) {
		if err != nil {
			t.Fatal(err)
		}
		switch f.Kind {
		case StreamFrameEvent:
			got = append(got, fmt.Sprintf("event %d", f.Event.Seq))
		case StreamFrameSynced:
			got = append(got, fmt.Sprintf("synced %d", f.Seq))
		case StreamFrameLive:
			got = append(got, "live "+string(f.Event.Type))
		default:
			got = append(got, string(f.Kind)+" "+string(f.Reason))
		}
	}
	want := []string{"event 1", "event 2", "event 3", "synced 3", "live message.partial", "synced 3", "event 4", "end deleted"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("frames\n got %q\nwant %q", got, want)
	}
	if len(s.query) != 3 || !strings.Contains(s.query[1], "after=2") || !strings.Contains(s.query[2], "after=3") ||
		!strings.Contains(s.query[0], "types=message.queued%2Csession.turn.started") || strings.Contains(s.query[0], "session=") {
		t.Errorf("queries %q", s.query)
	}
	if s.paths[0] != "/v1/sessions/ses_1/stream" || s.paths[2] != "/v1/sessions/ses_1/stream" {
		t.Errorf("paths %q", s.paths)
	}
	if s.conns[1].Get("Authorization") != "Bearer tok_2" || s.conns[2].Get("Authorization") != "Bearer tok_3" {
		t.Errorf("tokens %q %q", s.conns[1].Get("Authorization"), s.conns[2].Get("Authorization"))
	}
}

func TestStreamStopsOnA4xx(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeError(w, 401, "unauthenticated") }), Options{})
	for _, err := range c.Agent("agt_1").Events.Stream(context.Background(), StreamOptions{}) {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != ErrorCodeUnauthenticated {
			t.Fatalf("err %v", err)
		}
	}
}

func TestExecStream(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Idempotency-Key") != "" {
			t.Error("a streamed exec with a key")
		}
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("accept %q", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		frame(w, "stdout", 0, `{"data":"a\n"}`)
		frame(w, "stderr", 0, `{"data":"b"}`)
		frame(w, "exit", 0, `{"exitCode":3,"signal":null,"durationMs":12}`)
	}), Options{})
	var got []string
	for f, err := range c.Agent("agt_1").Exec.Stream(context.Background(), ExecRequest{Command: []string{"x"}}) {
		if err != nil {
			t.Fatal(err)
		}
		if f.Exit != nil {
			got = append(got, fmt.Sprintf("exit %d %d", *f.Exit.ExitCode, f.Exit.DurationMs))
			continue
		}
		got = append(got, string(f.Kind)+" "+f.Data)
	}
	if want := []string{"stdout a\n", "stderr b", "exit 3 12"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestExecRunCollectsTheStream(t *testing.T) {
	big, small := strings.Repeat("é", 300<<10), strings.Repeat("x", 10)
	outputs := []string{big, "x" + big, small}
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		frame(w, "stderr", 0, `{"data":"warn"}`)
		for _, out := range outputs {
			frame(w, "stdout", 0, `{"data":"`+out+`"}`)
		}
		frame(w, "exit", 0, `{"exitCode":3,"signal":null,"durationMs":12}`)
	}), Options{})
	run := func() ExecResult {
		res, err := c.Agent("agt_1").Exec.Run(context.Background(), ExecRequest{Command: []string{"x"}})
		if err != nil {
			t.Fatal(err)
		}
		return *res
	}
	want := ExecResult{ExecExit: ExecExit{ExitCode: Ptr(int32(3)), DurationMs: 12}, Stderr: "warn", Truncated: true,
		Stdout: big + "x" + strings.Repeat("é", 1<<19-1-300<<10)}
	if got := run(); !reflect.DeepEqual(got, want) {
		t.Errorf("truncated %v, %d bytes of stdout, stderr %q", got.Truncated, len(got.Stdout), got.Stderr)
	}
	outputs = []string{small, small}
	want.Stdout, want.Truncated = small+small, false
	if got := run(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestExecStreamThrowsItsErrorFrameWithTheResponseStatus(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		frame(w, "stdout", 0, `{"data":"a"}`)
		frame(w, "error", 0, `{"status":409,"error":{"code":"conflict","reason":"sandbox_lost","message":"lost","retryable":false,"retryAfterMs":null,"details":{}}}`)
	}), Options{})
	var kinds []ExecFrameKind
	var last error
	for f, err := range c.Agent("agt_1").Exec.Stream(context.Background(), ExecRequest{Command: []string{"x"}}) {
		if err != nil {
			last = err
			continue
		}
		kinds = append(kinds, f.Kind)
	}
	var apiErr *APIError
	if !reflect.DeepEqual(kinds, []ExecFrameKind{ExecFrameStdout}) || !errors.As(last, &apiErr) ||
		apiErr.Status != 409 || apiErr.Code != ErrorCodeConflict || apiErr.Reason != "sandbox_lost" || apiErr.Retryable {
		t.Fatalf("frames %v, err %#v", kinds, last)
	}
}

func TestTerminalsListReturnsEveryTerminal(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/agents/agt_1/terminals" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"a"},{"id":"b"}]}`)
	}), Options{})
	got, err := c.Agent("agt_1").Terminals.List(context.Background())
	if err != nil || len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestWatchReconnectsWithAResync(t *testing.T) {
	s := &sseServer{plays: []func(io.Writer, http.Flusher){
		func(w io.Writer, _ http.Flusher) {
			frame(w, "resync", 0, `{}`)
			frame(w, "change", 0, `{"path":"a.txt","change":"modified","to":null}`)
		},
		func(w io.Writer, _ http.Flusher) {
			frame(w, "resync", 0, `{}`)
			frame(w, "change", 0, `{"path":"a.txt","change":"moved","to":"b.txt"}`)
		},
	}}
	c := newTestClient(t, s, Options{})
	var got []string
	for ev, err := range c.Agent("agt_1").Files.Watch(context.Background(), "src") {
		if err != nil {
			break
		}
		if ev.Resync {
			got = append(got, "resync")
		} else {
			got = append(got, string(ev.Change.Change)+" "+ev.Change.Path)
		}
	}
	if want := []string{"resync", "modified a.txt", "resync", "moved a.txt"}; !reflect.DeepEqual(got, want) || s.query[0] != "path=src" {
		t.Errorf("got %q, queries %q", got, s.query)
	}
}

func TestAttachTerminal(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents/agt_1/terminals/term-1/attach" || r.Header.Get("Authorization") != "Bearer cred_test" {
			t.Errorf("%s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"paddock.terminal.v1"}})
		if err != nil {
			t.Error(err)
			return
		}
		if ws.Subprotocol() != "paddock.terminal.v1" {
			t.Errorf("subprotocol %q", ws.Subprotocol())
		}
		ctx := r.Context()
		ws.Write(ctx, websocket.MessageBinary, []byte("scrollback"))
		typ, b, _ := ws.Read(ctx)
		if typ != websocket.MessageText || string(b) != `{"resize":{"cols":120,"rows":40}}` {
			t.Errorf("resize %v %s", typ, b)
		}
		typ, b, _ = ws.Read(ctx)
		ws.Write(ctx, websocket.MessageBinary, append([]byte("echo:"), b...))
		ws.Write(ctx, websocket.MessageText, []byte(`{"exit":{"exitCode":0}}`))
		ws.Close(websocket.StatusNormalClosure, "")
	}), Options{})
	ctx := context.Background()
	conn, err := c.Agent("agt_1").Terminals.Attach(ctx, "term-1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if f, err := conn.Next(ctx); err != nil || f.Kind != TerminalConnectionState || f.State != ConnectionOpen {
		t.Fatalf("the attach's open %+v %v", f, err)
	}
	if f, err := conn.Next(ctx); err != nil || string(f.Data) != "scrollback" {
		t.Fatalf("first frame %+v %v", f, err)
	}
	if err := conn.Resize(ctx, 120, 40); err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, []byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	if f, err := conn.Next(ctx); err != nil || string(f.Data) != "echo:ls\n" {
		t.Fatalf("echo %+v %v", f, err)
	}
	if f, err := conn.Next(ctx); err != nil || f.Kind != TerminalExited || *f.ExitCode != 0 {
		t.Fatalf("exit %+v %v", f, err)
	}
	if _, err := conn.Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("after the exit %v", err)
	}
}

func TestRetriesFollowRetryableOrAnUnmarked5xx(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		calls  int
	}{
		{"plain 502", 502, "bad gateway", 3},
		{"plain 503", 503, "", 3},
		{"plain 429", 429, "slow down", 1},
		{"plain 408", 408, "", 1},
		{"retryable 429", 429, `{"error":{"code":"rate_limited","message":"m","retryable":true,"details":{}}}`, 3},
		{"retryable 500", 500, `{"error":{"code":"internal","message":"m","retryable":true,"details":{}}}`, 3},
		{"not retryable 503", 503, `{"error":{"code":"unavailable","reason":"sleeping","message":"m","retryable":false,"details":{}}}`, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := 0
			cl := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if strings.HasPrefix(c.body, "{") {
					w.Header().Set("Content-Type", "application/json")
				}
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}), Options{})
			_, err := cl.Agent("agt_1").Get(context.Background())
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != c.status || calls != c.calls {
				t.Fatalf("err %v after %d calls, want %d", err, calls, c.calls)
			}
			if apiErr.Retryable != (c.calls > 1) || streamRetryable(apiErr) != apiErr.Retryable {
				t.Fatalf("retryable %v, stream %v", apiErr.Retryable, streamRetryable(apiErr))
			}
		})
	}
}

func TestFilesWatchReconnectsOnlyOnARetryableError(t *testing.T) {
	for _, c := range []struct {
		name  string
		write func(http.ResponseWriter)
		calls int
	}{
		{"retryable 429", func(w http.ResponseWriter) { writeError(w, 429, "rate_limited") }, 2},
		{"not retryable 503", func(w http.ResponseWriter) {
			writeJSON(w, 503, map[string]any{"error": map[string]any{"code": "unavailable", "reason": "sleeping", "message": "m", "retryable": false, "details": map[string]any{}}})
		}, 1},
		{"plain 502", func(w http.ResponseWriter) { w.WriteHeader(502) }, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := 0
			cl := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls++
				n := calls
				mu.Unlock()
				if n == 1 {
					c.write(w)
					return
				}
				writeError(w, 404, "not_found")
			}), Options{})
			for _, err := range cl.Agent("agt_1").Files.Watch(context.Background(), "") {
				if err != nil {
					break
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if calls != c.calls {
				t.Fatalf("%d connections, want %d", calls, c.calls)
			}
		})
	}
}

func TestEveryRequestCarriesTheClient(t *testing.T) {
	for _, c := range []struct {
		name, client, want string
	}{
		{"default", "", "go/" + Version},
		{"named", "cli/1.2.3", "cli/1.2.3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			cl := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				got = append(got, r.Method+" "+r.Header.Get("Paddock-Client"))
				mu.Unlock()
				if r.Method == http.MethodGet {
					writeJSON(w, http.StatusOK, map[string]any{"data": []any{}, "nextCursor": nil})
					return
				}
				writeError(w, http.StatusNotFound, "not_found")
			}), Options{Client: c.client})
			if _, err := cl.Projects.ListPage(context.Background(), ListOptions{}); err != nil {
				t.Fatal(err)
			}
			_ = cl.Agent("agt_1").Delete(context.Background())
			mu.Lock()
			defer mu.Unlock()
			if want := []string{"GET " + c.want, "DELETE " + c.want}; !slices.Equal(got, want) {
				t.Fatalf("requests = %q, want %q", got, want)
			}
		})
	}
}
