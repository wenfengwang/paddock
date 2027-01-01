// SPDX-License-Identifier: AGPL-3.0-only

package host

import (
	"context"
	"encoding/json"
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

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host/hosttest"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/platform/server"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func quiet() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

var client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

type fake struct {
	name      string
	paths     []string
	unchecked bool
	check     error
	startErr  error
	events    *events
}

type events struct {
	mu  sync.Mutex
	log []string
}

func (e *events) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.log = append(e.log, s)
}

func (e *events) get() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.log...)
}

func newFake(name string, ev *events, paths ...string) *fake {
	return &fake{name: name, paths: paths, events: ev}
}

// served is the HTTP side of a process with these services.
func served(log *slog.Logger, nonce string, services ...*fake) http.Handler {
	b := &web{mux: http.NewServeMux(), nonce: nonce, checks: map[string][]check{}}
	for _, f := range services {
		f.Register(&Servers{HTTP: router{b.mux, f.name, log}, Health: b.health(f.name)})
	}
	return b.handler()
}

func part(name string, s Service) Part {
	return Part{Name: name, Build: func(context.Context, Deps) (Service, error) { return s, nil }}
}

// process is the options of one with these parts and a database.
func process(t *testing.T, httpAddr, grpcAddr string, parts ...Part) Options {
	t.Helper()
	f := &config.File{}
	if err := f.Database.URL.UnmarshalText([]byte(pgtest.URL(t))); err != nil {
		t.Fatal(err)
	}
	return Options{File: f, Log: quiet(), HTTP: httpAddr, GRPC: grpcAddr, Parts: parts}
}

func (f *fake) Register(s *Servers) {
	for _, p := range f.paths {
		s.HTTP.Handle(p, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("stream") != "" {
				ctx, cancel := server.UntilStop(r.Context())
				defer cancel()
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-ctx.Done()
				return
			}
			w.WriteHeader(http.StatusTeapot)
		}))
	}
	if !f.unchecked {
		s.Health("db", func(context.Context) error { return f.check })
	}
	if f.events != nil {
		f.events.add("register " + f.name)
	}
}

func (f *fake) Start(context.Context) error {
	if f.events != nil {
		f.events.add("start " + f.name)
	}
	return f.startErr
}

func (f *fake) Stop(context.Context) error {
	if f.events != nil {
		f.events.add("stop " + f.name)
	}
	return nil
}

func get(t *testing.T, h http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestRoutesCarryTheServiceHeader(t *testing.T) {
	models := newFake("models", nil, "/models/")
	models.unchecked = true
	h := served(quiet(), "", newFake("api", nil, "GET /v1/agents"), newFake("gateway", nil, "GET /v1/sessions/{id}/events", "POST /hooks/{id}"), models)
	for path, want := range map[string]string{"/v1/agents": "api", "/v1/sessions/s1/events": "gateway", "/models/v1/messages": "models"} {
		rec := get(t, h, http.MethodGet, path)
		if got := rec.Header().Get("X-Paddock-Service"); got != want {
			t.Errorf("%s: answered by %q, want %q", path, got, want)
		}
	}
	rec := get(t, h, http.MethodPost, "/hooks/con_1")
	if rec.Code != http.StatusTeapot || rec.Header().Get("X-Paddock-Service") != "gateway" {
		t.Fatalf("hook = %d %q", rec.Code, rec.Header().Get("X-Paddock-Service"))
	}
	for _, path := range []string{"/v2/nothing", "/v1/sessions/../agents", "/v1/%2e%2e/v1/agents", "//v1/agents", "/models"} {
		rec = get(t, h, http.MethodGet, path)
		var body struct {
			Error struct{ Code, Message string }
		}
		if rec.Code != http.StatusNotFound || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Error.Code != "not_found" {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
	}
}

func TestSingleServiceOwnsEveryHeader(t *testing.T) {
	h := served(quiet(), "", newFake("runtime", nil))
	for _, path := range []string{"/healthz", "/nope"} {
		if got := get(t, h, http.MethodGet, path).Header().Get("X-Paddock-Service"); got != "runtime" {
			t.Fatalf("%s: header %q", path, got)
		}
	}
}

func TestHealth(t *testing.T) {
	api, gw := newFake("api", nil), newFake("gateway", nil)
	gw.check = errors.New("down")
	h := served(quiet(), "", api, gw)
	type health struct {
		Service, Status string
		Checks          map[string]string
	}
	read := func(path string) (int, health) {
		rec := get(t, h, http.MethodGet, path)
		var b health
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatalf("%s: %v %s", path, err, rec.Body)
		}
		return rec.Code, b
	}
	if code, b := read("/healthz"); code != http.StatusServiceUnavailable || b.Status != "unavailable" ||
		b.Checks["api.db"] != "ok" || b.Checks["gateway.db"] != "down" {
		t.Fatalf("/healthz = %d %+v", code, b)
	}
	if code, b := read("/healthz/api"); code != http.StatusOK || b.Service != "api" || b.Checks["db"] != "ok" {
		t.Fatalf("/healthz/api = %d %+v", code, b)
	}
	if code, b := read("/healthz/gateway"); code != http.StatusServiceUnavailable || b.Service != "gateway" {
		t.Fatalf("/healthz/gateway = %d %+v", code, b)
	}
	if b := get(t, h, http.MethodGet, "/healthz").Body.String(); strings.Contains(b, "nonce") {
		t.Fatalf("/healthz without a nonce = %s", b)
	}
	h = served(quiet(), "n-1", api)
	var b struct{ Nonce string }
	if err := json.Unmarshal(get(t, h, http.MethodGet, "/healthz").Body.Bytes(), &b); err != nil || b.Nonce != "n-1" {
		t.Fatalf("/healthz nonce = %q, %v", b.Nonce, err)
	}
}

func TestCORS(t *testing.T) {
	h := served(quiet(), "", newFake("api", nil, "GET /v1/agents"))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	hosttest.CheckCORS(t, srv.URL+"/v1/agents")
	hosttest.CheckCORS(t, srv.URL+"/v1/unknown")
	if rec := get(t, h, http.MethodGet, "/healthz"); rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("CORS outside /v1")
	}
}

func TestDuplicatePatternPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	served(quiet(), "", newFake("api", nil, "GET /v1/x"), newFake("gateway", nil, "GET /v1/x"))
}

func waitHealthy(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		resp, err := client.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("never healthy")
}

func TestRunOrderAndDrain(t *testing.T) {
	ev := &events{}
	api, gw, rt := newFake("api", ev, "GET /v1/agents"), newFake("gateway", ev, "GET /v1/stream"), newFake("runtime", ev)
	ls := porttest.Listeners{}
	httpAddr, grpcAddr := ls.Bind(t, "127.0.0.1"), ls.Bind(t, "127.0.0.1")
	o := process(t, httpAddr, grpcAddr, part("api", api), part("gateway", gw), part("runtime", rt))
	o.Listen, o.Shutdown = ls.Listen, 2*time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, o) }()
	base := "http://" + httpAddr
	waitHealthy(t, base)

	conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if hc, err := grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{}); err != nil ||
		hc.Status != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("grpc health = %v, %v", hc, err)
	}

	resp, err := client.Get(base + "/v1/stream?stream=1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("Run waited for the shutdown grace period with a stream that has no end of its own")
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("stream did not end cleanly: %v", err)
	}
	want := []string{"register api", "register gateway", "register runtime", "start api", "start gateway", "start runtime",
		"stop runtime", "stop gateway", "stop api"}
	if got := ev.get(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestRunStopsStartedServicesWhenOneFails(t *testing.T) {
	ev := &events{}
	api, gw, rt := newFake("api", ev), newFake("gateway", ev), newFake("runtime", ev)
	gw.startErr = errors.New("boom")
	err := Run(context.Background(), process(t, "127.0.0.1:0", "127.0.0.1:0", part("api", api), part("gateway", gw), part("runtime", rt)))
	if err == nil || !strings.Contains(err.Error(), "start gateway: boom") {
		t.Fatalf("Run = %v", err)
	}
	want := []string{"register api", "register gateway", "register runtime", "start api", "start gateway", "stop api"}
	if got := ev.get(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestRunFailsOnABusyPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	err = Run(context.Background(), process(t, "127.0.0.1:0", ln.Addr().String(), part("api", newFake("api", nil))))
	if err == nil || !strings.Contains(err.Error(), "listen on") {
		t.Fatalf("Run = %v", err)
	}
}

type drainer struct {
	*fake
	url string
}

func (d *drainer) Drain(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		d.events.add("drain " + d.name + ": " + err.Error())
		return err
	}
	resp.Body.Close()
	d.events.add(fmt.Sprintf("drain %s: %d", d.name, resp.StatusCode))
	return nil
}

func TestRunDrainsBeforeStopping(t *testing.T) {
	ev := &events{}
	ls := porttest.Listeners{}
	httpAddr, grpcAddr := ls.Bind(t, "127.0.0.1"), ls.Bind(t, "127.0.0.1")
	gw := newFake("gateway", ev, "GET /v1/agents")
	rt := &drainer{fake: newFake("runtime", ev), url: "http://" + httpAddr + "/v1/agents"}
	o := process(t, httpAddr, grpcAddr, part("gateway", gw), part("runtime", rt))
	o.Listen, o.Shutdown = ls.Listen, time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, o) }()
	waitHealthy(t, "http://"+httpAddr)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
	want := []string{"register gateway", "register runtime", "start gateway", "start runtime",
		"drain runtime: 418", "stop runtime", "stop gateway"}
	if got := ev.get(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestAnInboxRequestIsPassedOnAsItCame(t *testing.T) {
	var log strings.Builder
	var got []string
	b := &web{mux: http.NewServeMux(), checks: map[string][]check{}}
	router{b.mux, "gateway", slog.New(slog.NewJSONHandler(&log, nil))}.Handle("/v1/inbox/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.RequestURI+" "+r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
	}))
	h := b.handler()
	for _, c := range []struct{ method, uri, path string }{
		{http.MethodPost, "/v1/inbox/k3f9x2", "/v1/inbox/k3f9x2"},
		{http.MethodPost, "/v1/inbox/k3f9x2//a/../b/%2e%2e/?q=//", "/v1/inbox/k3f9x2//a/../b/../"},
		{http.MethodOptions, "/v1/inbox/k3f9x2", "/v1/inbox/k3f9x2"},
	} {
		got = nil
		rec := get(t, h, c.method, c.uri)
		if rec.Code != http.StatusAccepted || len(got) != 1 || got[0] != c.method+" "+c.uri+" "+c.path {
			t.Errorf("%s %s = %d, and the agent got %q", c.method, c.uri, rec.Code, got)
		}
		for name := range rec.Header() {
			if strings.HasPrefix(name, "Access-Control-") {
				t.Errorf("%s %s answered with %s, which the agent did not give", c.method, c.uri, name)
			}
		}
	}
	if s := log.String(); strings.Contains(s, "k3f9x2") || !strings.Contains(s, `"path":"/v1/inbox/…"`) {
		t.Errorf("the log names an address, or not the request: %s", s)
	}
}

func TestRequestLogNamesTheClient(t *testing.T) {
	for _, c := range []struct{ sent, want string }{
		{"js-client/1.2.3", "js-client/1.2.3"},
		{strings.Repeat("x", 300), strings.Repeat("x", 256)},
	} {
		if got := loggedClient(t, c.sent); got != c.want {
			t.Fatalf("client = %q, want %q", got, c.want)
		}
	}
}

func loggedClient(t *testing.T, sent string) string {
	t.Helper()
	var buf strings.Builder
	var mu sync.Mutex
	log := slog.New(slog.NewJSONHandler(&lockedWriter{w: &buf, mu: &mu}, nil))
	h := served(log, "", newFake("api", nil, "GET /v1/agents"))
	req := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	req.Header.Set("Paddock-Client", sent)
	h.ServeHTTP(httptest.NewRecorder(), req)
	mu.Lock()
	defer mu.Unlock()
	for line := range strings.Lines(buf.String()) {
		var entry struct {
			Msg    string `json:"msg"`
			Path   string `json:"path"`
			Client string `json:"client"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Msg == "http request" && entry.Path == "/v1/agents" {
			return entry.Client
		}
	}
	t.Fatalf("no request log in %s", buf.String())
	return ""
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
