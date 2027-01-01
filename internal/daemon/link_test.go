// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const waitReply = time.Minute

func TestHello(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	h := e.gw.Hellos()[0]
	if h.GetProtocolVersion() != fakegateway.Protocol || h.GetStart() != linkv1.Start_START_FIRST_BOOT || h.GetInstanceId() == "" || h.GetDaemonVersion() != "0.1.0" {
		t.Fatalf("hello %v", h)
	}
	e.reconnect()
	if h2 := e.gw.Hellos()[1]; h2.GetInstanceId() != h.GetInstanceId() {
		t.Fatal("a reconnect changed the instance id")
	}
	e.boot(linkv1.Start_START_RESTART)
	if h3 := e.gw.Hellos()[2]; h3.GetInstanceId() == h.GetInstanceId() || h3.GetStart() != linkv1.Start_START_RESTART {
		t.Fatalf("new process hello %v", h3)
	}
}

func TestStoredFramesAreResentUntilAcked(t *testing.T) {
	e := newEnv(t, types.Capabilities{})
	a, c, m := e.open("ses_1")
	e.gw.HoldAcks(true)
	c.Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), textMessage("main", "one"))
	e.gw.Wait(func() bool { return len(e.sessionLog("ses_1")) == 6 })
	if e.d.link.Unacked() == 0 {
		t.Fatal("frames acked while acks are held")
	}
	e.gw.Disconnect()
	a.Emit(textMessage("main", "two"))
	e.gw.HoldAcks(false)
	e.reconnect()
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"session.thread.started main",
		"session.turn.started main origin=user",
		"message.accepted main "+m,
		"message.created main assistant.text",
		"message.created main assistant.text",
		"session.turn.ended main completed",
	)
	if e.d.link.Unacked() != 0 {
		t.Fatal("frames left unacked")
	}
}

func TestAWelcomeThatDoesNotKnowTheConversationYetDoesNotEndIt(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, _ := e.open("ses_1")
	e.gw.SetDown(true)
	e.gw.Wait(func() bool { return !e.d.link.Connected() })
	c.Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	e.sync()
	e.comesBack()
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")

	e.waitUse(e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Instructions = "Be kind.\n" }))
	e.gw.UserText("ses_1", "again")
	if b := e.op.Next(t); b.Opts.Conversation == nil || *b.Opts.Conversation != "hs_1" {
		t.Errorf("the harness starts again with the conversation %v", b.Opts.Conversation)
	}
}

func TestHeartbeat(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.clk.Advance(HeartbeatInterval)
	e.gw.Wait(func() bool { return e.gw.Heartbeats() == 1 })
	e.sync()
	e.clk.Advance(HeartbeatInterval)
	e.gw.Wait(func() bool { return e.gw.Heartbeats() == 2 })
}

func TestPartialThrottle(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	delta := func(s string) adapter.Event {
		return on("main", &corev1.MessagePartialData{MessageId: "k", Kind: "assistant.text", Text: s})
	}
	a.Emit(delta("a"), delta("b"), delta("c"))
	e.gw.Wait(func() bool { return len(e.gw.Live()) == 1 })
	e.sync()
	time.Sleep(20 * time.Millisecond)
	e.sync()
	if n := len(e.gw.Live()); n != 1 {
		t.Fatalf("%d partials inside the interval", n)
	}
	e.clk.Advance(PartialInterval)
	e.gw.Wait(func() bool { return len(e.gw.Live()) == 2 })
	if got := e.gw.Live()[1].GetPartial().GetData().GetText(); got != "abc" {
		t.Fatalf("snapshot %q", got)
	}
	big := make([]byte, PartialBytes)
	for i := range big {
		big[i] = 'x'
	}
	a.Emit(delta(string(big)))
	e.gw.Wait(func() bool { return len(e.gw.Live()) == 3 })
	ids := []string{}
	for _, f := range e.gw.Live() {
		ids = append(ids, f.GetPartial().GetData().GetMessageId())
	}
	if ids[0] != ids[1] || ids[1] != ids[2] {
		t.Fatalf("message ids %v", ids)
	}
}

func TestLiveFramesAreDroppedWhileDisconnected(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	e.gw.Disconnect()
	e.gw.Wait(func() bool { return !e.gw.Connected() })
	e.gw.Wait(func() bool { return !e.d.link.Connected() })
	a.Emit(finished("main", message(types.KindAssistantToolCall, "c1", `{"tool":"shell","rawName":"Bash","input":{"command":"ls"}}`)),
		on("main", &corev1.MessageProgressData{CallId: "c1", Text: "out"}))
	e.gw.Wait(func() bool {
		var ok bool
		done := make(chan struct{})
		e.d.post(func() {
			ok = e.d.sessions["ses_1"].live.progress["c1"] != nil
			close(done)
		})
		<-done
		return ok
	})
	e.reconnect()
	if n := len(e.gw.Live()); n != 0 {
		t.Fatalf("%d live frames", n)
	}
}

func TestEnvHidesSecrets(t *testing.T) {
	t.Setenv("DEPLOY_TOKEN", "")
	t.Setenv("OLD_TOKEN", "")
	t.Setenv("API_KEY", "")
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.secretEnv = filepath.Join(t.TempDir(), "secrets.json")
	writeSecrets := func(content string) {
		if err := os.WriteFile(e.secretEnv, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSecrets(`{"credentials":[],"secrets":[{"name":"DEPLOY_TOKEN","value":"real-deploy","hosts":[]},{"name":"OLD_TOKEN","value":"real-old","hosts":[]},{"name":"API_KEY","value":"real-api","hosts":[]}]}`)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	if os.Getenv("DEPLOY_TOKEN") != "real-deploy" {
		t.Fatalf("the harness opened without the secret's variable")
	}
	writeSecrets(`{"credentials":[],"secrets":[{"name":"DEPLOY_TOKEN","value":"real-deploy","hosts":[]},{"name":"API_KEY","value":"real-api","hosts":[]}]}`)
	e.running("ses_2")
	if _, set := os.LookupEnv("OLD_TOKEN"); set {
		t.Fatal("a secret no longer bound stayed in the daemon's environment")
	}
	st := a.State()
	st.Env = map[string]string{"PATH": "/usr/bin", "DEPLOY_TOKEN": "real-deploy", "OLD_TOKEN": "real-old", "API_KEY": "harness-api"}
	a.SetState(st)
	a.Emit(turnEnded(types.OutcomeCompleted))
	var env map[string]*corev1.NullableString
	e.gw.Wait(func() bool {
		env = e.liveFacts("ses_1").GetEnv().GetValues()
		return len(env) == 4
	})
	if env["PATH"].GetValue() != "/usr/bin" {
		t.Fatalf("env %v", env)
	}
	for _, k := range []string{"DEPLOY_TOKEN", "OLD_TOKEN", "API_KEY"} {
		if v, ok := env[k]; !ok || v.Value != nil {
			t.Errorf("%s: %v, want present with a null value", k, v)
		}
	}

	n := len(e.applied("ses_1"))
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Env: map[string]string{"DEPLOY_TOKEN": "x", "API_KEY": "y", "OLD_TOKEN": ""}})
	ev := e.waitApplied("ses_1", n+1)
	if got := changeJSON(t, ev, "env"); got != `{"change":"env","from":{"API_KEY":null,"DEPLOY_TOKEN":null,"OLD_TOKEN":null},"to":{"API_KEY":"y","DEPLOY_TOKEN":"x","OLD_TOKEN":null},"action":"added"}` {
		t.Fatalf("env change %s", got)
	}
}

func TestQueries(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	deadline := t0.Add(minute)
	w := e.gw.Request(linkv1.Query_QUERY_WORK, deadline, waitReply).GetResult().GetWork()
	if w.GetHold() || w.GetHolds() == nil || len(w.GetHolds().GetValues()) != 0 {
		t.Errorf("work %v", w)
	}
	if r := e.gw.Request(linkv1.Query(99), deadline, waitReply); r.GetError().GetCode() != "failed" {
		t.Fatalf("unknown query %v", r)
	}
	if r := e.gw.Request(linkv1.Query_QUERY_WORK, t0.Add(-time.Second), 200*time.Millisecond); r != nil {
		t.Fatalf("a reply past the deadline %v", r)
	}
}

// TestHelloPreviousVersionOnlyWithUpdate: previous_version is set only with
// START_UPDATE (263 section 5.4).
func TestHelloPreviousVersionOnlyWithUpdate(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.previous = "0.0.9"
	e.boot(linkv1.Start_START_RESTART)
	if h := e.gw.Hellos()[1]; h.GetPreviousVersion() != "" {
		t.Fatalf("restart hello %v", h)
	}
	e.boot(linkv1.Start_START_UPDATE)
	if h := e.gw.Hellos()[2]; h.GetPreviousVersion() != "0.0.9" || h.GetStart() != linkv1.Start_START_UPDATE {
		t.Fatalf("update hello %v", h)
	}
}

// TestWorkReplyFollowsReportedEvents: the events an adapter reports before a
// Work request reach the log in order, and before the reply.
func TestWorkReplyFollowsReportedEvents(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(on("sub", &corev1.SessionThreadStartedData{Kind: "subagent"}))
	e.gw.WaitLog("ses_1", "session.thread.started sub")
	for i := range 20 {
		a.Emit(on("sub", &corev1.SessionTurnStartedData{Origin: proto.String("user")}), textMessage("sub", fmt.Sprint(i)),
			over("sub", types.OutcomeCompleted))
	}
	a.Emit(on("sub", &corev1.SessionThreadEndedData{Outcome: "completed"}))
	r := e.gw.Request(linkv1.Query_QUERY_WORK, t0.Add(minute), waitReply)
	if r.GetResult().GetWork() == nil {
		t.Fatalf("reply %v", r)
	}
	// Every event the adapter reported before the reply was sent is in a
	// frame before it.
	frames := e.gw.Frames()
	var sawEnd bool
	for _, f := range frames {
		for _, ev := range f.GetAppend().GetEvents() {
			if ev.GetType() == "session.thread.ended" && ev.GetThreadId() == "sub" {
				sawEnd = true
			}
		}
		if f.GetReply().GetRequestId() != "" {
			break
		}
	}
	if !sawEnd {
		t.Fatal("the thread end is not in a frame before the Work reply")
	}
	want := []string{}
	for range 20 {
		want = append(want, "session.turn.started sub", "message.created sub assistant.text", "session.turn.ended sub completed")
	}
	want = append(want, "session.thread.ended sub completed")
	got := e.log("ses_1")
	got = got[len(got)-len(want):]
	if !slices.Equal(got, want) {
		t.Fatalf("log:\n  %s", strings.Join(got, "\n  "))
	}
}

// TestRunClosesAnAdapterOpenedAfterItsEnd: an Open in flight when the
// daemon stops is waited for, and its adapter is closed.
func TestRunClosesAnAdapterOpenedAfterItsEnd(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	gate := make(chan struct{})
	e.op.SetGate(gate)
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hello")
	<-e.op.Started
	e.cancel()
	select {
	case <-e.errc:
		t.Fatal("Run returned with an Open in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(gate)
	<-e.errc
	e.cancel = nil
	a := e.op.Next(t)
	if !a.Closed() {
		t.Fatal("the adapter opened after Run ended is not closed")
	}
}

// TestRunClosesEveryAdapterBeforeItReturns.
func TestRunClosesEveryAdapterBeforeItReturns(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	e.stop()
	if !a.Closed() {
		t.Fatal("Run returned before closing the adapter")
	}
}
