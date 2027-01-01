// SPDX-License-Identifier: AGPL-3.0-only

package service_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const shutdown = time.Minute

// running starts the gateway as the process of a deployment, with nobody but the test to stop it.
func running(t *testing.T) (e *env, httpAddr string, stop func(), done <-chan error) {
	ls := porttest.Listeners{}
	httpAddr, grpcAddr, others := ls.Bind(t, "127.0.0.1"), ls.Bind(t, "127.0.0.1"), ls.Bind(t, "127.0.0.1")
	e = &env{t: t, ctx: t.Context(), db: storetest.Open(t), api: &api{bundles: map[string][]byte{}}, runtime: &runtime{}, daemonAddr: ls.Bind(t, "127.0.0.1")}
	seed, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if e.credKey, err = signedtoken.ParseKeys(seed); err != nil {
		t.Fatal(err)
	}
	fakes := grpc.NewServer()
	svcv1.RegisterApiServer(fakes, e.api)
	svcv1.RegisterRuntimeServer(fakes, e.runtime)
	ln, _ := ls.Listen("tcp", others)
	go fakes.Serve(ln)
	t.Cleanup(fakes.Stop)
	f, problems := config.Parse(fmt.Appendf(nil, `deployment: { public_url: "http://%s" }
database: { url: %q }
keys: { runtime_public: [%q] }
api: { internal_addr: %q }
gateway: { instance_addr: %q, internal_addr: %q }
runtime: { internal_addr: %q }
`, httpAddr, e.db.URL, strings.TrimSpace(e.credKey.PublicKeys()), others, grpcAddr, grpcAddr, others), config.RoleGateway)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	ctx, stop := context.WithCancel(e.ctx)
	t.Cleanup(stop)
	ended := make(chan error, 1)
	go func() {
		ended <- host.Run(ctx, host.Options{File: f, Log: slog.New(slog.DiscardHandler), Listen: ls.Listen, HTTP: httpAddr, GRPC: grpcAddr, Daemon: e.daemonAddr,
			Parts: []host.Part{service.Part(service.Config{})}, Shutdown: shutdown})
	}()
	if resp, err := http.Get("http://" + httpAddr + "/healthz"); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatal(resp, err)
	}
	if e.conn, err = server.Dial(grpcAddr); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.conn.Close() })
	return e, httpAddr, stop, ended
}

func TestAStopEndsStreamsAndWatchesAtOnce(t *testing.T) {
	e, addr, stop, done := running(t)
	agent := e.createAgent()
	do := func(method, path, body string) *http.Response {
		req, _ := http.NewRequestWithContext(e.ctx, method, "http://"+addr+path, strings.NewReader(body))
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %v, %v", method, path, res, err)
		}
		return res
	}
	made := do("POST", "/v1/agents/"+agent+"/sessions", `{}`)
	defer made.Body.Close()
	var created struct{ Session struct{ ID string } }
	if err := json.NewDecoder(made.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	open := map[string]*bufio.Reader{"/v1/agents/" + agent + "/stream": nil, "/v1/sessions/" + created.Session.ID + "/watch": nil}
	for path := range open {
		res := do("GET", path, "")
		defer res.Body.Close()
		open[path] = bufio.NewReader(res.Body)
		for line := ""; line != "event: synced\n"; {
			var err error
			if line, err = open[path].ReadString('\n'); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
		}
	}
	stop()
	stopped := time.Now()
	for path, stream := range open {
		if _, err := io.Copy(io.Discard, stream); err != nil || time.Since(stopped) > shutdown/2 {
			t.Errorf("%s ended with %v after %s", path, err, time.Since(stopped))
		}
	}
	if err := <-done; err != nil || time.Since(stopped) > shutdown/2 {
		t.Errorf("Run = %v after %s", err, time.Since(stopped))
	}
}

func TestAStopFinishesAWebhookThatIsStillArriving(t *testing.T) {
	e, httpAddr, stop, done := running(t)
	agent := e.createAgent()
	store := e.db.Store(eventstore.Options{})
	inboxtest.Commit(t, store, inbox.New(inbox.Options{Store: store, Pool: e.db.Pool}), time.Now(), inboxtest.Change(agent, 1, inboxtest.Webhook("github", "d1")))
	var address string
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT address FROM gw_inbox_entries WHERE agent_id = $1`, agent).Scan(&address); err != nil {
		t.Fatal(err)
	}
	token, err := e.credKey.Issue(signedtoken.AudienceGateway, agent, "prj_1", time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	as := signedtoken.WithBearer(e.ctx, token)
	conn, err := server.Dial(e.daemonAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	daemon := linkv1.NewDaemonGatewayClient(conn)
	stream, err := daemon.Connect(as)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: &linkv1.Hello{AgentId: agent, DaemonVersion: "0.1.0",
		ProtocolVersion: link.ProtocolVersion, InstanceId: ids.New("dmn"), Start: linkv1.Start_START_FIRST_BOOT}}}); err != nil {
		t.Fatal(err)
	}
	if f, err := stream.Recv(); err != nil || f.GetWelcome() == nil {
		t.Fatal(f, err)
	}

	sender, err := net.Dial("tcp", httpAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	answer := bufio.NewReader(sender)
	fmt.Fprintf(sender, "POST /v1/inbox/%s HTTP/1.1\r\nHost: %s\r\nContent-Length: 4\r\nExpect: 100-continue\r\n\r\n", address, httpAddr)
	if resp, err := http.ReadResponse(answer, nil); err != nil || resp.StatusCode != http.StatusContinue {
		t.Fatal(resp, err)
	}
	stop()
	for {
		c, err := net.Dial("tcp", httpAddr)
		if errors.Is(err, syscall.ECONNREFUSED) {
			break
		}
		if err == nil {
			c.Close()
		}
		time.Sleep(time.Millisecond)
	}
	io.WriteString(sender, "ping")

	var ev *linkv1.InboxEvent
	for ev == nil {
		f, err := stream.Recv()
		if err != nil {
			t.Fatalf("the daemon's link ended before the webhook was handled: %v", err)
		}
		ev = f.GetInboxEvent()
	}
	if body := string(ev.GetRequest().GetBody()); body != "ping" {
		t.Errorf("the function gets %q", body)
	}
	resp, err := daemon.FinishInboxRun(as, &linkv1.FinishInboxRunRequest{Ref: ev.GetRef(), Commit: ev.GetCommit(), StartedAt: corejson.FormatTime(time.Now()),
		Response: &linkv1.InboxResponse{Status: 200, Body: []byte("pong")}})
	if err != nil || resp.GetStale() || resp.GetError() != "" {
		t.Errorf("the function's result = %v, %v", resp, err)
	}
	if got, err := http.ReadResponse(answer, nil); err != nil || got.StatusCode != http.StatusOK {
		t.Errorf("the sender got %v, %v", got, err)
	}
	for err = nil; err == nil; {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.Unavailable {
		t.Errorf("the daemon's link ended with %v, want %v", err, server.ErrStopping)
	}
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
}
