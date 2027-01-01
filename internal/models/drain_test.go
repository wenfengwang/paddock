// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	apimigrations "github.com/wenfengwang/paddock/internal/apisvc/migrations"
	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/pgdb"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestStopDuringClientCancellation(t *testing.T) {
	x := newEnv(t)
	const event = `data: {"type":"message_start","message":{"usage":{"input_tokens":12,"output_tokens":1,"speed":"fast"}}}` + "\n\n"
	x.anthropic.replyAndHold("text/event-stream", []byte(event))
	writes := make(chan usage.ModelCall, 1)
	resume := make(chan struct{})
	x.h.Record = func(ctx context.Context, c usage.ModelCall) error {
		writes <- c
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, x.srv.URL+"/v1/messages", strings.NewReader(`{"model":"claude-haiku-5-5","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+x.token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadFull(resp.Body, make([]byte, len(event))); err != nil {
		t.Fatal(err)
	}
	stop, release := context.WithTimeout(t.Context(), time.Minute)
	defer release()
	stopped := make(chan error, 1)
	go func() { stopped <- x.srv.Config.Shutdown(stop) }()
	cancel()
	select {
	case c := <-writes:
		if c.OK || c.ReportKind != usage.ReportPartial || c.ServedSpeed != "fast" || c.Usage != (usage.Tokens{Input: 12, Output: 1}) {
			t.Errorf("cancelled call: %+v", c)
		}
	case <-stop.Done():
		t.Fatal("no usage after cancellation")
	}
	select {
	case err := <-stopped:
		t.Fatalf("stopped before writing usage: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(resume)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

type drainAPI struct{ svcv1.UnimplementedApiServer }

func (drainAPI) AllowUse(context.Context, *svcv1.AllowUseRequest) (*svcv1.AllowUseResponse, error) {
	return &svcv1.AllowUseResponse{Allowed: true}, nil
}

func TestStandaloneModelDrain(t *testing.T) {
	if path := os.Getenv("PADDOCK_TEST_DRAIN_FILE"); path != "" {
		f, err := config.Load(path, config.RoleModels)
		if err != nil {
			t.Fatal(err)
		}
		f.Models.Listen = "127.0.0.1:0"
		ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
		defer stop()
		if err := Serve(ctx, f, slog.New(slog.NewJSONHandler(os.Stdout, nil))); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, tc := range []string{"complete", "interrupt", "blocked usage"} {
		t.Run(tc, func(t *testing.T) { testModelDrain(t, tc) })
	}
}

type drainProcess struct {
	cmd         *exec.Cmd
	log         *bufio.Reader
	db          *pgxpool.Pool
	addr, token string
}

func startDrainProcess(t *testing.T, ctx context.Context, vendor string, budget time.Duration) drainProcess {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dsn := pgtest.URL(t)
	db, err := pgdb.OpenPool(ctx, dsn)
	check(err)
	t.Cleanup(db.Close)
	check(migrate.Apply(ctx, db, apimigrations.Service, apimigrations.FS()))
	_, err = db.Exec(ctx, `INSERT INTO api_projects (id, name, created_at) VALUES ($1, 'drain', now())`, projectID)
	check(err)
	_, err = db.Exec(ctx, `INSERT INTO api_agent_registry (id, project_id, template_name, sandbox_provider, created_event, state, created_at)
VALUES ($1, $2, 't', 'e2b', 'evt_1', 'active', now())`, agentID, projectID)
	check(err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	api := grpc.NewServer()
	svcv1.RegisterApiServer(api, drainAPI{})
	go api.Serve(ln)
	t.Cleanup(api.Stop)

	seed, err := signedtoken.NewKey()
	check(err)
	keys, err := signedtoken.ParseKeys(seed)
	check(err)
	token, err := keys.Issue(signedtoken.AudienceModels, agentID, projectID, time.Now(), time.Now().Add(time.Hour))
	check(err)
	path := filepath.Join(t.TempDir(), config.FileName)
	file := fmt.Sprintf(`deployment: { name: drain }
database: { url: %q }
keys: { runtime_public: [%s], encryption: %s }
api: { internal_addr: %q }
models:
  shutdown_seconds: %.0f
  providers: [{ name: fake, protocols: [openai], api_key: fake, base_url: %q }]
  catalog: { gpt-5.5: { provider: fake } }
`, dsn, keys.PublicKey(), base64.StdEncoding.EncodeToString(make([]byte, 32)), ln.Addr(), budget.Seconds(), vendor)
	check(os.WriteFile(path, []byte(file), 0o600))
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStandaloneModelDrain$")
	cmd.Env = append(os.Environ(), "PADDOCK_TEST_DRAIN_FILE="+path)
	out, err := cmd.StdoutPipe()
	check(err)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	check(cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Wait()
		}
		if t.Failed() {
			t.Log(stderr.String())
		}
	})
	log := bufio.NewReader(out)
	line, err := log.ReadBytes('\n')
	check(err)
	var listening struct{ Addr string }
	if err := json.Unmarshal(line, &listening); err != nil || !strings.HasPrefix(listening.Addr, "http ") {
		t.Fatalf("not listening: %s", line)
	}
	return drainProcess{cmd: cmd, log: log, db: db, addr: strings.TrimPrefix(listening.Addr, "http "), token: token}
}

func testModelDrain(t *testing.T, mode string) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const first = `data: {"type":"response.created","response":{"usage":{"input_tokens":12,"output_tokens":1,"total_tokens":13}}}` + "\n\n"
	const answer = `{"status":"completed","usage":{"input_tokens":12,"output_tokens":4,"total_tokens":16}}`
	const last = `data: {"type":"response.completed","response":` + answer + "}\n\n"
	var calls, cancelled atomic.Int32
	short := make(chan struct{})
	release := make(chan struct{})
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls.Add(1)
		stream := bytes.Contains(body, []byte(`"stream":true`))
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, first)
			w.(http.Flusher).Flush()
		}
		finish := release
		if r.Header.Get("X-Test-Call") == "short" {
			finish = short
		}
		select {
		case <-r.Context().Done():
			cancelled.Add(1)
		case <-ctx.Done():
		case <-finish:
			if stream {
				io.WriteString(w, last)
			} else {
				io.WriteString(w, answer)
			}
		}
	}))
	t.Cleanup(vendor.Close)
	budget := 2 * time.Second
	if mode == "blocked usage" {
		budget *= 3
	}
	p := startDrainProcess(t, ctx, vendor.URL, budget)
	base := "http://" + p.addr
	u, err := url.Parse(base)
	check(err)
	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.FlushInterval = -1
	proxy.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex()
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	request := func(origin, session string, stream bool) *http.Request {
		body := fmt.Sprintf(`{"model":"gpt-5.5","stream":%t}`, stream)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/v1/responses", strings.NewReader(body))
		check(err)
		req.Header.Set("Authorization", "Bearer "+p.token)
		req.Header.Set(usage.SessionHeader, session)
		req.Header.Set("X-Test-Call", session)
		return req
	}
	streams := make(map[string]io.Reader)
	for session, origin := range map[string]string{"direct": base, "proxy": front.URL, "short": base} {
		resp, err := http.DefaultClient.Do(request(origin, session, true))
		check(err)
		defer resp.Body.Close()
		prefix := make([]byte, len(first))
		_, err = io.ReadFull(resp.Body, prefix)
		if err != nil || resp.StatusCode != 200 || string(prefix) != first {
			t.Fatalf("%s: %d, first event %q, %v", session, resp.StatusCode, prefix, err)
		}
		streams[session] = resp.Body
	}
	nonstream := make(chan string, 1)
	req := request(base, "plain", false)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			nonstream <- ""
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		nonstream <- string(data)
	}()
	waitFor(t, func() bool { return calls.Load() == 4 })
	if mode == "blocked usage" {
		tx, err := p.db.Begin(ctx)
		check(err)
		defer tx.Rollback(ctx)
		_, err = tx.Exec(ctx, "LOCK TABLE api_usage_records IN ACCESS EXCLUSIVE MODE")
		check(err)
	}
	if mode == "complete" {
		time.Sleep(budget + 100*time.Millisecond)
	}
	start := time.Now()
	check(p.cmd.Process.Signal(syscall.SIGTERM))
	waitFor(t, func() bool {
		conn, err := net.Dial("tcp", p.addr)
		if err == nil {
			conn.Close()
		}
		return errors.Is(err, syscall.ECONNREFUSED)
	})
	interrupted := mode == "interrupt"
	close(short)
	if mode == "blocked usage" {
		time.Sleep(budget / 2)
	}
	if !interrupted {
		close(release)
	}
	for session, stream := range streams {
		data, err := io.ReadAll(stream)
		if interrupted && session != "short" {
			if !errors.Is(err, io.ErrUnexpectedEOF) || len(data) != 0 {
				t.Errorf("%s: expected an interrupted response, got %q, %v", session, data, err)
			}
		} else if err != nil || string(data) != last {
			t.Errorf("%s: final event %q, %v", session, data, err)
		}
	}
	if got := <-nonstream; interrupted && got != "" || !interrupted && got != answer {
		t.Errorf("non-streamed answer %q", got)
	}
	rest, err := io.ReadAll(p.log)
	check(err)
	exit := p.cmd.Wait()
	elapsed := time.Since(start)
	if ctx.Err() != nil || calls.Load() != 4 || (exit == nil) != (mode == "complete") {
		t.Fatalf("exit after %v: %v; %d upstream calls; %s", elapsed, exit, calls.Load(), rest)
	}
	if mode == "blocked usage" {
		if elapsed < budget-100*time.Millisecond || elapsed >= budget+budget/2 {
			t.Errorf("HTTP and cleanup did not share the budget of %v: %v", budget, elapsed)
		}
		if !bytes.Contains(rest, []byte("model cleanup")) || !bytes.Contains(rest, []byte("deadline exceeded")) {
			t.Fatalf("missing cleanup timeout: %s", rest)
		}
		return
	}
	if interrupted {
		waitFor(t, func() bool { return cancelled.Load() == 3 })
		if elapsed < budget*7/10 || bytes.Count(rest, []byte("model response interrupted by shutdown")) != 3 ||
			!bytes.Contains(rest, []byte("deadline exceeded")) {
			t.Fatalf("expected three explicit interruptions after drain (%v): %s", elapsed, rest)
		}
	}
	for _, session := range []string{"direct", "proxy", "plain", "short"} {
		cut := interrupted && session != "short"
		var count int
		var ok bool
		var kind string
		var in, output int
		check(p.db.QueryRow(ctx, `SELECT count(*), bool_and((doc->>'ok')::bool), min(doc->>'reportKind'), sum((doc#>>'{usage,inputTokens}')::int), sum((doc#>>'{usage,outputTokens}')::int)
FROM api_usage_records WHERE doc->>'session'=$1`, session).Scan(&count, &ok, &kind, &in, &output))
		wantKind, wantIn, wantOut := usage.ReportFinal, 12, 4
		if cut {
			wantKind, wantOut = usage.ReportPartial, 1
			if session == "plain" {
				wantKind, wantIn, wantOut = usage.ReportMissing, 0, 0
			}
		}
		if count != 1 || ok == cut || kind != wantKind || in != wantIn || output != wantOut {
			t.Errorf("%s after exit: %d calls, ok=%t, report=%s, tokens=%d/%d", session, count, ok, kind, in, output)
		}
	}
}
