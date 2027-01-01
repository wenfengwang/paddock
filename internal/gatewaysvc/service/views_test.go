// SPDX-License-Identifier: AGPL-3.0-only

package service_test

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestAGatewayRenewsWhatAnotherVersionWrote(t *testing.T) {
	e := newEnv(t, false)
	agent := e.createAgent()
	for range 3 {
		session := e.createSession(agent, nil)
		e.daemonEvent(agent, session, ids.New("trn"), time.Now(), &corev1.EventData{
			Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user"), Triggers: []*corev1.Trigger{}}}})
	}
	stored := func() string {
		var out string
		if err := e.db.Pool.QueryRow(e.ctx, `SELECT (SELECT string_agg(s::text, '' ORDER BY session_id) FROM gw_sessions s) || (SELECT string_agg(o::text, '' ORDER BY session_id, kind, id) FROM gw_view_objects o)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	want := stored()
	for _, sql := range []string{`UPDATE gw_sessions SET fold = fold + 1, state = ''`, `UPDATE gw_view_objects SET kind = 'old', data = ''`} {
		if _, err := e.db.Pool.Exec(e.ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.gw.Start(e.ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the sessions' state", func() bool { return stored() == want })
}

// TestNoReadAsksTheDaemon: whoever looks at an agent's sessions, once or for as long as he likes, wakes no sandbox and asks no daemon,
// however much runs there.
func TestNoReadAsksTheDaemon(t *testing.T) {
	e := newEnv(t, false)
	agent := e.createAgent()
	session, turn := e.createSession(agent, nil), ids.New("trn")
	add := func(thread, turn, typ, data string) {
		ev := &corev1.Event{SessionId: &session, ThreadId: &thread, Actor: &corev1.Actor{Kind: "agent"}, Data: storetest.Data(typ, data)}
		if turn != "" {
			ev.TurnId = &turn
		}
		storetest.Append(t, e.gw.Store().Log(agent), ev)
	}
	add("main", turn, "session.turn.started", `{"origin":"user"}`)
	add("sub_1", "", "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":true}`)
	add("sub_1", "trn_sub", "session.turn.started", `{"origin":"agent"}`)
	add("main", turn, "session.task.started", `{"taskId":"bash_1","kind":"shell"}`)

	token, err := e.credKey.Issue(signedtoken.AudienceGateway, agent, "prj_1", time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(signedtoken.WithBearer(e.ctx, token))
	defer cancel()
	daemon, err := linkv1.NewDaemonGatewayClient(e.conn).Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: &linkv1.Hello{AgentId: agent, DaemonVersion: "0.1.0",
		ProtocolVersion: link.ProtocolVersion, InstanceId: ids.New("dmn"), Start: linkv1.Start_START_FIRST_BOOT}}}); err != nil {
		t.Fatal(err)
	}
	asked, last := make(chan *linkv1.Request, 100), make(chan struct{})
	go func() {
		for {
			f, err := daemon.Recv()
			if err != nil {
				return
			}
			if r := f.GetRequest(); r != nil {
				asked <- r
			}
			for _, q := range f.GetSessionChanged().GetSession().GetQueued() {
				if q.GetMessage().GetId() == "msg_last" {
					close(last)
				}
			}
		}
	}()
	get := func(path string) *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("%s: %v, %v", path, res, err)
		}
		t.Cleanup(func() { res.Body.Close() })
		return res
	}
	until := func(watch *bufio.Reader, path, want string) {
		t.Helper()
		for {
			line, err := watch.ReadString('\n')
			if err != nil {
				t.Fatalf("%s: %v before %q", path, err, want)
			}
			if strings.Contains(line, want) {
				return
			}
		}
	}
	watches := map[string]*bufio.Reader{}
	for _, path := range []string{"/v1/sessions/" + session + "/watch", "/v1/agents/" + agent + "/sessions/watch", "/v1/sessions/" + session + "/stream", "/v1/agents/" + agent + "/stream"} {
		watches[path] = bufio.NewReader(get(path).Body)
		until(watches[path], path, "event: synced")
	}
	for _, sandbox := range []string{"slept", "woke"} {
		for _, path := range []string{"", "/view", "/history", "/history?threadId=sub_1", "/turns/" + turn, "/threads", "/threads/sub_1", "/tasks", "/tasks/bash_1", "/events"} {
			get("/v1/sessions/" + session + path)
		}
		for _, path := range []string{"/v1/agents/" + agent + "/sessions", "/v1/projects/prj_1/sessions", "/v1/agents/" + agent + "/events", "/v1/agents/" + agent + "/harnesses"} {
			get(path)
		}
		storetest.Append(t, e.gw.Store().Log(agent), &corev1.Event{Data: storetest.Data("agent.sandbox."+sandbox, `{}`)})
		for path, watch := range watches {
			if !strings.HasSuffix(path, session+"/watch") && !strings.HasSuffix(path, "/sessions/watch") {
				continue
			}
			until(watch, path, "event: session")
		}
	}
	add("main", "", "message.queued", `{"message":{"id":"msg_last","kind":"user.text","text":"hello","replyTo":null,"metadata":{}}}`)
	<-last
	if len(asked) != 0 || e.runtime.wakes.Load() != 0 {
		t.Fatalf("the reads asked the daemon %d times, first for %v, and woke the sandbox %d times", len(asked), <-asked, e.runtime.wakes.Load())
	}
}
