// SPDX-License-Identifier: AGPL-3.0-only

package link_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/server"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestWelcomeCarriesTheRecoveryState(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	e.exec(`UPDATE gw_sessions SET system_prompt = 'be brief' WHERE session_id = $1`, s)
	queuedEvent, messageID := e.queueUser(s, "hello")
	deleted := e.createSession()
	e.apiAppend(e.apiEvent("session.lifecycle.deleted", &deleted, &corev1.EventData{Data: &corev1.EventData_SessionLifecycleDeleted{SessionLifecycleDeleted: &corev1.SessionLifecycleDeletedData{}}}))
	before := e.head()

	_, w := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))

	if w.GetProtocolVersion() != link.ProtocolVersion || w.GetEpoch() != uint64(before.Epoch+1) {
		t.Fatalf("welcome version %d epoch %d, want %d and %d", w.GetProtocolVersion(), w.GetEpoch(), link.ProtocolVersion, before.Epoch+1)
	}
	if w.GetDaemonRelease().GetVersion() != "0.1.0" || w.GetReboot() != nil {
		t.Fatalf("welcome release %v reboot %v", w.GetDaemonRelease(), w.GetReboot())
	}
	if got := e.head(); got.Offset != before.Offset {
		t.Fatalf("a FIRST_BOOT Hello appended %v", types(e.events(before.Offset)))
	}
	if !proto.Equal(w.GetAgentLive(), e.dir.live) {
		t.Fatalf("the welcome has %v, want %v", w.GetAgentLive(), e.dir.live)
	}
	if len(w.GetSessions()) != 1 {
		t.Fatalf("welcome has %d sessions, want the one not deleted", len(w.GetSessions()))
	}
	st := w.GetSessions()[0]
	if st.GetSessionId() != s || st.GetSystemPrompt() != "be brief" || st.GetCwd() != "/work" || st.GetConfig().GetModel() != "claude-opus-5-5" || st.GetHarness() != "claude-code" {
		t.Fatalf("session state %v", st)
	}
	if st.GetMainTurn() != nil || st.HarnessSessionId != nil || st.GetLastApplied() != nil || st.GetSandboxChange() != nil {
		t.Fatalf("a new session has recovery state %v", st)
	}
	if len(st.GetQueued()) != 1 || st.GetQueued()[0].GetEventId() != queuedEvent || st.GetQueued()[0].GetMessage().GetId() != messageID || st.GetQueued()[0].GetActor().GetKind() != "user" {
		t.Fatalf("queued %v", st.GetQueued())
	}
}

func TestModelMessageStopRequiresTheNamedOpenTurn(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	q, m := e.queueUser(s, "first")
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	turn := d.openTurn(s, q, m)
	stop := func(id, reason string) *linkv1.Event {
		data := &corev1.EventData{Data: &corev1.EventData_SessionModelMessageStopped{SessionModelMessageStopped: &corev1.SessionModelMessageStoppedData{
			ModelMessageId: id, StopReason: reason,
		}}}
		return dev("session.model_message.stopped", data, inSession(s), onTurn("main", turn))
	}
	for _, alter := range []func(*linkv1.Event){
		func(ev *linkv1.Event) { ev.Type = "session.model.message_stopped" },
		func(ev *linkv1.Event) { ev.ThreadId = nil },
		func(ev *linkv1.Event) { ev.TurnId = nil },
		func(ev *linkv1.Event) { ev.ThreadId = ptr("child") },
	} {
		ev := stop("m1", "tool_use")
		alter(ev)
		d.rejected(ev)
	}
	d.rejected(stop("", "tool_use"))
	d.rejected(stop("m1", ""))
	before := e.head().Offset
	ev := stop("m1", "tool_use")
	d.appended(ev)
	d.appended(ev)
	evs := e.events(before)
	if len(evs) != 1 || evs[0].Type != ev.Type || evs[0].Id != ev.Id {
		t.Fatalf("stored model stops after retry: %v", evs)
	}
	d.appended(dev("session.turn.ended", turnEnded("completed", nil), inSession(s), onTurn("main", turn)))
	d.rejected(stop("m2", "end_turn"))
}

// TestScriptedDaemon drives the gateway through every daemon frame and every
// frame the log follower sends.
func TestScriptedDaemon(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	q1, m1 := e.queueUser(s, "first")
	d, w := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	if len(w.GetSessions()[0].GetQueued()) != 1 {
		t.Fatalf("welcome queued %v", w.GetSessions()[0].GetQueued())
	}

	// Append: a new conversation, a turn taking the queued message, a
	// config apply and the reply.
	d.appended(dev("session.thread.started", threadStarted("main", ptr("hs-1")), inSession(s), byActor("system"),
		func(ev *linkv1.Event) { ev.ThreadId = ptr("main") }))
	turn := d.openTurn(s, q1, m1)
	d.appended(dev("session.config.applied", &corev1.EventData{Data: &corev1.EventData_SessionConfigApplied{SessionConfigApplied: &corev1.SessionConfigAppliedData{
		Config: &corev1.Config{Model: ptr("claude-opus-5-5")},
	}}}, inSession(s), byActor("system")))

	// Partial and Progress reach the log's live subscribers and take no
	// offset.
	sub := storetest.Read(e.ctx, t, e.log(), e.head().Offset, eventstore.Filter{SessionID: &s})
	headBefore := e.head().Offset
	msgID := ids.New("msg")
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Partial{Partial: &linkv1.Partial{
		SessionId: s, ThreadId: "main", TurnId: turn, OccurredAt: nowString(),
		Data: &corev1.MessagePartialData{MessageId: msgID, Kind: "assistant.text", Text: "Hel"},
	}}})
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Progress{Progress: &linkv1.Progress{
		SessionId: s, ThreadId: "main", TurnId: turn, OccurredAt: nowString(),
		Data: &corev1.MessageProgressData{CallId: "call_1", Text: "ok"},
	}}})
	for _, want := range []string{"message.partial", "message.progress"} {
		item, err := sub.Next()
		if err != nil {
			t.Fatal(err)
		}
		if item.Live == nil || item.Live.Event.Type != want || item.Live.Event.TurnId == nil || *item.Live.Event.TurnId != turn {
			t.Fatalf("live item %+v, want %s", item, want)
		}
		if want == "message.partial" && item.Live.Key != msgID {
			t.Fatalf("partial keyed %q, want %q", item.Live.Key, msgID)
		}
	}
	if e.head().Offset != headBefore {
		t.Fatal("a live frame took an offset")
	}

	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_LiveReport{LiveReport: &linkv1.LiveReport{
		SessionId: s, Facts: &corev1.LiveFacts{Model: ptr("claude-opus-5-5")}, CheckedAt: nowString(),
	}}})
	waitFor(t, func() bool { return e.fold(s).Live().GetFacts().GetModel() == "claude-opus-5-5" })
	if e.head().Offset != headBefore {
		t.Fatal("a live report took an offset")
	}
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_HarnessReport{HarnessReport: &linkv1.HarnessReport{
		Harness: "claude-code", Commands: &corev1.CommandList{Values: []*corev1.Command{{Name: "review"}}}, CheckedAt: nowString(),
	}}})
	for deadline := time.Now().Add(wait); ; {
		hs, err := livefacts.Harnesses(e.ctx, e.db.Pool, e.agent, []string{"claude-code"})
		if err != nil {
			t.Fatal(err)
		}
		if h := hs.GetHarnesses()[0]; h.GetCheckedAt() != "" && h.GetCommands().GetValues()[0].GetName() == "review" && h.Subagents == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the harness report is not stored: %v", hs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if e.head().Offset != headBefore {
		t.Fatal("a harness report took an offset")
	}
	reply := assistantText("Hello")
	reply.Id = msgID
	d.appended(dev("message.created", created(reply), inSession(s), onTurn("main", turn)))

	// The follower: a message queued by another writer arrives in its session.
	q2, m2 := e.queueUser(s, "second")
	if to, qf := d.queued(); to != s || qf.GetEventId() != q2 || qf.GetMessage().GetId() != m2 || qf.GetActor().GetKind() != "user" {
		t.Fatalf("%s got %v", to, qf)
	}
	d.appended(dev("message.accepted", accepted(m2), inSession(s), onTurn("main", turn), caused(q2), byActor("user")))
	end := dev("session.turn.ended", turnEnded("completed", nil), inSession(s), onTurn("main", turn))
	d.appended(end)

	// A system notice the daemon queues comes back in the same way.
	notice := systemNotice("interrupted")
	d.appended(dev("message.queued", queuedData(notice), inSession(s), byActor("system"), caused(end.GetId())))
	if to, qf := d.queued(); to != s || qf.GetMessage().GetId() != notice.GetId() {
		t.Fatalf("%s got %v, want the notice", to, qf)
	}

	// Other writers' changes arrive as SessionChanged, AgentLive and
	// SessionDeleted, in log order.
	s2 := e.createSession()
	settings := e.apiEvent("session.config.updated", &s2, &corev1.EventData{Data: &corev1.EventData_SessionConfigUpdated{SessionConfigUpdated: &corev1.SessionConfigUpdatedData{
		To: &corev1.LayerConfig{PermissionMode: ptr("auto")},
	}}})
	e.apiAppend(settings)
	commit := e.commit("c2", "claude-haiku-5")
	e.apiAppend(commit)
	del := e.apiEvent("session.lifecycle.deleted", &s2, &corev1.EventData{Data: &corev1.EventData_SessionLifecycleDeleted{SessionLifecycleDeleted: &corev1.SessionLifecycleDeletedData{}}})
	e.apiAppend(del)

	var got []string
	for len(got) < 4 {
		f := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetAck() == nil })
		switch fr := f.GetFrame().(type) {
		case *linkv1.GatewayFrame_SessionChanged:
			st, what := fr.SessionChanged.GetSession(), "opened"
			if fr.SessionChanged.ConfigCause != nil {
				what = "settings"
				if fr.SessionChanged.GetConfigCause() != settings.Id || st.GetConfig().GetPermissionMode() != "auto" {
					t.Fatalf("session settings %v", fr.SessionChanged)
				}
			}
			if st.GetSessionId() != s2 || st.GetCwd() != "/work" {
				t.Fatalf("session %s %v", what, st)
			}
			got = append(got, what)
		case *linkv1.GatewayFrame_AgentLive:
			if v := fr.AgentLive.GetLive(); fr.AgentLive.GetCause() != commit.Id || v.GetCommit() != "c2" || v.GetDefinition().GetConfig().GetModel() != "claude-haiku-5" {
				t.Fatalf("the live version %v", fr.AgentLive)
			}
			got = append(got, "live")
		case *linkv1.GatewayFrame_SessionDeleted:
			if fr.SessionDeleted.GetSessionId() != s2 || fr.SessionDeleted.GetEventId() != del.Id {
				t.Fatalf("session deleted %v", fr.SessionDeleted)
			}
			got = append(got, "deleted")
		default:
			t.Fatalf("unexpected frame %v", f)
		}
	}
	if want := []string{"opened", "settings", "live", "deleted"}; !slices.Equal(got, want) {
		t.Fatalf("follower frames %v, want %v", got, want)
	}

	// What the daemon tells of the versions is of no session.
	d.appended(dev("agent.commit.start_failed", &corev1.EventData{Data: &corev1.EventData_AgentCommitStartFailed{AgentCommitStartFailed: &corev1.AgentCommitStartFailedData{
		Commit: "c2", SessionId: s, Attempt: 1, Error: &corev1.HarnessError{Type: "auth_failed", Message: "no key"}}}}))
	d.appended(dev("agent.setup.completed", &corev1.EventData{Data: &corev1.EventData_AgentSetupCompleted{AgentSetupCompleted: &corev1.AgentSetupCompletedData{Commit: "c2"}}}))
	d.appended(dev("agent.setup.failed", &corev1.EventData{Data: &corev1.EventData_AgentSetupFailed{AgentSetupFailed: &corev1.AgentSetupFailedData{Commit: "c2", Message: "setup.sh exited 1"}}}))

	// A frame in flight for the deleted session is rejected as
	// session_deleted.
	if r := d.rejected(dev("session.error.raised", &corev1.EventData{Data: &corev1.EventData_SessionErrorRaised{SessionErrorRaised: &corev1.SessionErrorRaisedData{}}}, inSession(s2))); r != "session_deleted" {
		t.Fatalf("rejection %q, want session_deleted", r)
	}

	// Heartbeat and Reply are not acked.
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
	done := make(chan *linkv1.Work)
	go func() {
		w, _ := e.gateway("gw1").Work(e.ctx, e.agent, time.Now().Add(wait))
		done <- w
	}()
	req := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetRequest() != nil }).GetRequest()
	if req.GetQuery() != linkv1.Query_QUERY_WORK || req.GetRequestId() == "" || req.GetDeadline() == nil {
		t.Fatalf("request %v", req)
	}
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Reply{Reply: &linkv1.Reply{RequestId: req.GetRequestId(), Outcome: &linkv1.Reply_Result{Result: &linkv1.QueryResult{Result: &linkv1.QueryResult_Work{Work: &linkv1.Work{Hold: true}}}}}}})
	if w := <-done; !w.GetHold() {
		t.Fatalf("reply %v", w)
	}

	// The log holds what the frames recorded.
	all := e.events(0)
	want := []string{"agent.lifecycle.created", "session.lifecycle.created", "message.queued", "session.thread.started", "session.turn.started", "message.accepted",
		"session.config.applied", "message.created", "message.queued", "message.accepted", "session.turn.ended", "message.queued",
		"session.lifecycle.created", "session.config.updated", "agent.commit.accepted", "session.lifecycle.deleted",
		"agent.commit.start_failed", "agent.setup.completed", "agent.setup.failed"}
	if got := types(all); !slices.Equal(got, want) {
		t.Fatalf("log\n%v\nwant\n%v", got, want)
	}
	// The second Welcome reflects the log.
	d.close()
	_, w2 := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	st := w2.GetSessions()[0]
	if st.GetHarnessSessionId() != "hs-1" || st.GetMainTurn().GetTurnId() != turn || st.GetMainTurn().GetEnd().GetOutcome() != "completed" ||
		st.GetLastApplied().GetModel() != "claude-opus-5-5" || len(st.GetQueued()) != 1 || st.GetQueued()[0].GetMessage().GetId() != notice.GetId() {
		t.Fatalf("second welcome session %v", st)
	}
	if w2.GetAgentLive().GetLive().GetCommit() != "c2" {
		t.Fatalf("second welcome's live version %v", w2.GetAgentLive())
	}
}

func TestHelloStartReasons(t *testing.T) {
	cases := []struct {
		start linkv1.Start
		want  []string
	}{
		{linkv1.Start_START_FIRST_BOOT, nil},
		{linkv1.Start_START_REBOOT, nil},
		{linkv1.Start_START_CRASH, nil},
		{linkv1.Start_START_RESTART, nil},
		{linkv1.Start_START_UPDATE, []string{"agent.daemon.upgraded"}},
	}
	for _, tc := range cases {
		t.Run(tc.start.String(), func(t *testing.T) {
			e := newEnv(t)
			s := e.createSession()
			idle := e.createSession()
			q, m := e.queueUser(s, "work")
			d1, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
			turn := d1.openTurn(s, q, m)
			d1.close()
			before := e.head().Offset

			h := hello(e.agent, "inst-2", tc.start)
			h.DaemonVersion = "0.1.1"
			if tc.start == linkv1.Start_START_UPDATE {
				h.PreviousVersion = "0.1.0"
			}
			_, w := e.connect("gw1", h)
			added := e.events(before)
			if got := types(added); !slices.Equal(got, tc.want) {
				t.Fatalf("Hello appended %v, want %v", got, tc.want)
			}
			for _, ev := range added {
				if u := ev.GetData().GetAgentDaemonUpgraded(); u.GetFrom() != "0.1.0" || u.GetTo() != "0.1.1" {
					t.Fatalf("upgraded %s", ev.GetData())
				}
			}
			for _, st := range w.GetSessions() {
				mt := st.GetMainTurn()
				if st.GetSessionId() == s && (mt.GetTurnId() != turn || mt.GetEnd() != nil) {
					t.Fatalf("the main turn that the new daemon has to end %v", mt)
				}
				if st.GetSessionId() == idle && mt != nil {
					t.Fatalf("idle session has a main turn %v", mt)
				}
			}
		})
	}
}

func TestTheHelloEndsWhatAGoneDaemonLeftRunning(t *testing.T) {
	const asks = `{"questions":[{"id":"q1","prompt":"ok?","options":[],"multiSelect":false,"freeText":true}]}`
	beside := []string{"session.task.killed bash_1", "session.thread.killed sub_bg trn_bg", "session.thread.killed sub_new"}
	const foreground = "session.thread.killed sub_fg trn_fg"
	all := slices.Insert(slices.Clone(beside), 2, foreground)
	for _, c := range []struct {
		name     string
		instance string
		start    linkv1.Start
		before   func(e *env, d *daemon, s, turn string)
		want     []string
	}{
		{"after a crash, with an open turn", "inst-2", linkv1.Start_START_CRASH, nil, nil},
		{"after a crash, with a turn that has a stop", "inst-2", linkv1.Start_START_CRASH, func(e *env, _ *daemon, s, _ string) { e.stop(s) }, beside},
		{"after a crash, beside an idle main thread", "inst-2", linkv1.Start_START_CRASH, func(_ *env, d *daemon, s, turn string) {
			d.appended(dev("session.turn.ended", turnEnded("completed", nil), inSession(s), onTurn("main", turn)))
		}, all},
		{"after a planned restart, beside an idle main thread", "inst-2", linkv1.Start_START_RESTART, func(_ *env, d *daemon, s, turn string) {
			d.appended(dev("session.turn.ended", turnEnded("completed", nil), inSession(s), onTurn("main", turn)))
		}, all},
		{"after an update", "inst-2", linkv1.Start_START_UPDATE, func(e *env, _ *daemon, s, _ string) { e.stop(s) }, []string{"agent.daemon.upgraded"}},
		{"after an update, with an open turn", "inst-2", linkv1.Start_START_UPDATE, nil, []string{"agent.daemon.upgraded"}},
		{"on a new link of the same daemon", "inst-1", linkv1.Start_START_CRASH, func(e *env, _ *daemon, s, _ string) { e.stop(s) }, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			s := e.createSession()
			q, m := e.queueUser(s, "work")
			d1, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
			turn := d1.openTurn(s, q, m)
			for _, child := range []struct{ id, turn, data string }{
				{"sub_fg", "trn_fg", `{"kind":"subagent","parentThreadId":"main","spawnedBy":{"turnId":"` + turn + `","messageId":"msg_call"},"background":false}`},
				{"sub_bg", "trn_bg", `{"kind":"subagent","parentThreadId":"main","background":true}`},
				{"sub_new", "", `{"kind":"subagent","parentThreadId":"main","background":true}`},
			} {
				start := dev("session.thread.started", storetest.Data("session.thread.started", child.data), inSession(s), onTurn(child.id, turn))
				start.TurnId = nil
				d1.appended(start)
				if child.turn != "" {
					d1.appended(dev("session.turn.started", turnStarted("agent", nil), inSession(s), onTurn(child.id, child.turn)))
				}
			}
			question := dev("session.question.asked", storetest.Data("session.question.asked", asks), inSession(s), onTurn("sub_bg", "trn_bg"))
			d1.appended(question)
			d1.appended(dev("session.task.started", storetest.Data("session.task.started", `{"taskId":"bash_1","kind":"shell"}`), inSession(s), onTurn("main", turn)))
			if c.before != nil {
				c.before(e, d1, s, turn)
			}
			d1.close()
			before := e.head().Offset

			d2, _ := e.connect("gw1", hello(e.agent, c.instance, c.start))
			var got []string
			for _, ev := range e.events(before) {
				is := []string{ev.Type, ev.Data.GetSessionTaskKilled().GetTaskId()}
				if th := ev.Data.GetSessionThreadKilled(); th != nil {
					is = []string{ev.Type, ev.GetThreadId(), ev.GetTurnId()}
				}
				if reason := ev.Data.GetSessionThreadKilled().GetReason() + ev.Data.GetSessionTaskKilled().GetReason(); reason != "" && reason != "not_running" {
					t.Errorf("%s has the reason %q", ev.Type, reason)
				}
				got = append(got, strings.TrimSpace(strings.Join(is, " ")))
			}
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Fatalf("the hello wrote %q, want %q", got, c.want)
			}
			if c.start == linkv1.Start_START_UPDATE && c.before == nil {
				d2.appended(dev("session.turn.ended", turnEnded("interrupted", ptr("daemon_update")), inSession(s), onTurn("main", turn)))
				fg, _ := e.fold(s).Turn("trn_fg")
				bg, _ := e.fold(s).Turn("trn_bg")
				bash, _ := e.fold(s).Task("bash_1")
				for _, reason := range []string{fg.GetReason(), bg.GetReason(), bash.GetReason()} {
					if reason != "daemon_update" {
						t.Errorf("beside the turn are %v, %v and %v", fg, bg, bash)
					}
				}
				if busy, asks, err := projection.Busy(e.ctx, e.db.Pool, e.agent); err != nil || asks || len(busy) > 0 {
					t.Errorf("the agent is not quiet: %v %v %v", busy, asks, err)
				}
			}
			if !slices.Contains(c.want, beside[0]) {
				return
			}
			bg, _ := e.fold(s).Turn("trn_bg")
			if bg.GetState() != "killed" || bg.GetReason() != "not_running" || bg.Items[0].GetId() != question.Id || bg.Items[0].GetState() != "closed" {
				t.Errorf("the subagent that asked is %v", bg)
			}
			if fg, _ := e.fold(s).Turn("trn_fg"); (fg.GetState() == "running") != !slices.Contains(c.want, foreground) {
				t.Errorf("the subagent in the foreground is %v", fg)
			}
			if c.start == linkv1.Start_START_CRASH && !slices.Contains(c.want, foreground) {
				d2.appended(dev("session.turn.ended", turnEnded("stopped", nil), inSession(s), onTurn("main", turn)))
				if fg, _ := e.fold(s).Turn("trn_fg"); fg.GetState() != "killed" || fg.GetReason() != "stopped" {
					t.Errorf("the subagent in the foreground of the stopped turn is %v", fg)
				}
			}
		})
	}
}

// What a daemon finds gone it ends itself. The harness may still say how it ended: both are in the log, and the harness's word is shown.
func TestTheHarnessHasTheLastWordOnAnEnd(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	d.appended(dev("session.thread.started", threadStarted("subagent", nil), inSession(s), onTurn("sub_1", "trn_1")))
	d.appended(dev("session.turn.started", turnStarted("agent", nil), inSession(s), onTurn("sub_1", "trn_1")))
	d.appended(dev("session.task.started", storetest.Data("session.task.started", `{"taskId":"bash_1","kind":"shell"}`), inSession(s), onTurn("sub_1", "trn_1")))
	before := e.head().Offset
	shown := func() string {
		tr, _ := e.fold(s).Turn("trn_1")
		tk, _ := e.fold(s).Task("bash_1")
		return strings.Join([]string{tr.GetState(), tr.GetReason(), tk.GetState(), tk.GetReason()}, " ")
	}

	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_LiveReport{LiveReport: &linkv1.LiveReport{SessionId: s, Work: &corev1.LiveWork{}, AsOf: &e.events(before - 1)[0].Id}}})
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_LiveReport{LiveReport: &linkv1.LiveReport{SessionId: s, Facts: &corev1.LiveFacts{Model: ptr("opus")}, CheckedAt: nowString()}}})
	waitFor(t, func() bool { return e.fold(s).Live() != nil })
	if got := shown(); got != "running  running " || e.head().Offset != before {
		t.Fatalf("a report without them ended something: %q, %v", got, types(e.events(before)))
	}

	d.appended(dev("session.thread.killed", storetest.Data("session.thread.killed", `{"reason":"not_running"}`), inSession(s), onTurn("sub_1", "trn_1"), byActor("system")))
	d.appended(dev("session.task.killed", storetest.Data("session.task.killed", `{"taskId":"bash_1","reason":"not_running"}`), inSession(s), onTurn("sub_1", "trn_1"), byActor("system")))
	if got := shown(); got != "killed not_running killed not_running" {
		t.Fatalf("after the daemon's word: %q", got)
	}
	d.appended(dev("session.turn.ended", turnEnded("completed", nil), inSession(s), onTurn("sub_1", "trn_1")))
	d.appended(dev("session.task.ended", storetest.Data("session.task.ended", `{"taskId":"bash_1","outcome":"failed","exitCode":1}`), inSession(s), onTurn("sub_1", "trn_1")))
	if got := shown(); got != "completed  failed " {
		t.Fatalf("after the harness's word: %q", got)
	}
	if got, want := types(e.events(before)), []string{"session.thread.killed", "session.task.killed", "session.turn.ended", "session.task.ended"}; !slices.Equal(got, want) {
		t.Fatalf("the log has %v, want %v", got, want)
	}
}

func TestReconnectWithTheSameInstanceAppendsNothing(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	q, m := e.queueUser(s, "work")
	d1, w1 := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_CRASH))
	turn := d1.openTurn(s, q, m)
	d1.close()
	before := e.head()

	d2, w2 := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_CRASH))
	if after := e.head(); after.Offset != before.Offset || w2.GetEpoch() <= w1.GetEpoch() {
		t.Fatalf("reconnect: head %+v to %+v, epoch %d to %d", before, after, w1.GetEpoch(), w2.GetEpoch())
	}
	if mt := w2.GetSessions()[0].GetMainTurn(); mt.GetTurnId() != turn || mt.GetEnd() != nil {
		t.Fatalf("a reconnect ended the turn: %v", mt)
	}
	d2.appended(dev("session.turn.ended", turnEnded("completed", nil), inSession(s), onTurn("main", turn)))
}

func TestRebootInWelcome(t *testing.T) {
	e := newEnv(t)
	e.createSession()
	e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))

	// The runtime raises the epoch, then appends agent.sandbox.rebooted.
	storetest.Raise(t, e.log())
	reboot := e.apiEvent("agent.sandbox.rebooted", nil, rebootedData("daemon_hung"))
	e.apiAppend(reboot)

	_, w := e.connect("gw1", hello(e.agent, "inst-2", linkv1.Start_START_REBOOT))
	if w.GetReboot().GetEventId() != reboot.Id || w.GetReboot().GetReason() != "daemon_hung" {
		t.Fatalf("welcome reboot %v, want %s", w.GetReboot(), reboot.Id)
	}
	_, w = e.connect("gw1", hello(e.agent, "inst-2", linkv1.Start_START_REBOOT))
	if w.GetReboot().GetEventId() != reboot.Id {
		t.Fatalf("a reconnect lost the reboot: %v", w.GetReboot())
	}
	_, w = e.connect("gw1", hello(e.agent, "inst-3", linkv1.Start_START_CRASH))
	if w.GetReboot() != nil {
		t.Fatalf("a later instance got the reboot %v", w.GetReboot())
	}

	// A cold boot only Hello reveals: Welcome.reboot is unset, so the
	// daemon records the cold boot itself; its reconnect then gets it.
	d4, w := e.connect("gw1", hello(e.agent, "inst-4", linkv1.Start_START_REBOOT))
	if w.GetReboot() != nil {
		t.Fatalf("reboot %v, want none", w.GetReboot())
	}
	cold := dev("agent.sandbox.rebooted", rebootedData("cold_boot"), byActor("system"))
	d4.appended(cold)
	if r := d4.rejected(dev("agent.sandbox.rebooted", rebootedData("daemon_hung"), byActor("system"))); !strings.Contains(r, "cold_boot") {
		t.Fatalf("rejection %q", r)
	}
	d4.close()
	_, w = e.connect("gw1", hello(e.agent, "inst-4", linkv1.Start_START_REBOOT))
	if w.GetReboot().GetEventId() != cold.GetId() || w.GetReboot().GetReason() != "cold_boot" {
		t.Fatalf("reboot %v, want the cold boot %s", w.GetReboot(), cold.GetId())
	}

	// A daemon started by a reboot hangs, and the runtime reboots its
	// sandbox again. The hung process reconnecting does not take the new
	// reboot: only a new instance started with START_REBOOT does.
	e.connect("gw1", hello(e.agent, "inst-5", linkv1.Start_START_REBOOT))
	storetest.Raise(t, e.log())
	again := e.apiEvent("agent.sandbox.rebooted", nil, rebootedData("daemon_hung"))
	e.apiAppend(again)
	if _, w = e.connect("gw1", hello(e.agent, "inst-5", linkv1.Start_START_REBOOT)); w.GetReboot() != nil {
		t.Fatalf("the hung daemon's reconnect got the reboot %v", w.GetReboot())
	}
	if _, w = e.connect("gw1", hello(e.agent, "inst-6", linkv1.Start_START_REBOOT)); w.GetReboot().GetEventId() != again.Id {
		t.Fatalf("reboot %v, want %s", w.GetReboot(), again.Id)
	}
}

func TestResendAfterReconnect(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	q, m := e.queueUser(s, "work")
	d1, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	turn := ids.New("trn")
	frame := []*linkv1.Event{
		dev("session.turn.started", turnStarted("user", nil), inSession(s), onTurn("main", turn)),
		dev("message.accepted", accepted(m), inSession(s), onTurn("main", turn), caused(q), byActor("user")),
	}
	// The frame is applied, but the daemon loses the stream before it
	// reads the ack, so it keeps the frame in its resend queue.
	d1.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Append{Append: &linkv1.Append{Frame: 1, Events: frame}}})
	waitFor(t, func() bool { return e.head().Offset == 5 })
	d1.close()
	before := e.head().Offset

	d2, w := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	if mt := w.GetSessions()[0].GetMainTurn(); mt.GetTurnId() != turn {
		t.Fatalf("welcome main turn %v", mt)
	}
	d2.appended(frame...)
	next := dev("message.created", created(assistantText("done")), inSession(s), onTurn("main", turn))
	d2.appended(next)
	added := e.events(before)
	if got := types(added); !slices.Equal(got, []string{"message.created"}) || added[0].Id != next.GetId() {
		t.Fatalf("after the resend the log got %v", got)
	}
}

func TestRejectedFrameDoesNotBlockTheNext(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	q, m := e.queueUser(s, "work")
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	turn := d.openTurn(s, q, m)
	d.appended(dev("session.turn.ended", turnEnded("completed", nil), inSession(s), onTurn("main", turn)))

	bad := map[string]*linkv1.Event{
		"a type the daemon may not write":     dev("session.lifecycle.created", &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{Harness: "claude-code", Config: &corev1.LayerConfig{}, Metadata: &structpb.Struct{}}}}, inSession(ids.New("ses"))),
		"a type that does not match its data": dev("message.created", accepted(m), inSession(s), onTurn("main", turn)),
		"a user message queued by the daemon": dev("message.queued", queuedData(userText("x")), inSession(s)),
		"a message on an ended turn":          dev("message.created", created(assistantText("late")), inSession(s), onTurn("main", turn)),
		"accepting a message not queued":      dev("message.accepted", accepted(m), inSession(s), caused(q)),
		"an unknown session":                  dev("session.error.raised", &corev1.EventData{Data: &corev1.EventData_SessionErrorRaised{SessionErrorRaised: &corev1.SessionErrorRaisedData{}}}, inSession(ids.New("ses"))),
		"an id that is not an event id":       dev("message.created", created(assistantText("x")), inSession(s), withID("not-an-id")),
		"no id":                               dev("session.context.compacted", &corev1.EventData{Data: &corev1.EventData_SessionContextCompacted{SessionContextCompacted: &corev1.SessionContextCompactedData{}}}, inSession(s), withID("")),
		"no time":                             dev("session.context.compacted", &corev1.EventData{Data: &corev1.EventData_SessionContextCompacted{SessionContextCompacted: &corev1.SessionContextCompactedData{}}}, inSession(s), func(ev *linkv1.Event) { ev.OccurredAt = "" }),
		"a NUL in a time":                     dev("message.created", created(assistantText("x")), inSession(s), func(ev *linkv1.Event) { ev.OccurredAt = "2026-12-03T10:00:00.000Z\x00" }),
		"no session":                          dev("session.error.raised", &corev1.EventData{Data: &corev1.EventData_SessionErrorRaised{SessionErrorRaised: &corev1.SessionErrorRaisedData{}}}),
		"a second open turn on a thread":      dev("session.turn.started", turnStarted("user", nil), inSession(s), onTurn("main", ids.New("trn"))),
	}
	q2, m2 := e.queueUser(s, "more")
	turn2 := d.openTurn(s, q2, m2)
	before := e.head().Offset
	for name, ev := range bad {
		t.Run(name, func(t *testing.T) {
			d.t = t
			d.rejected(ev)
			// The next frame is applied.
			d.appended(dev("session.context.compacted", &corev1.EventData{Data: &corev1.EventData_SessionContextCompacted{SessionContextCompacted: &corev1.SessionContextCompactedData{}}}, inSession(s), onTurn("main", turn2)))
		})
	}
	d.t = t
	added := e.events(before)
	for _, ev := range added {
		if ev.Type != "session.context.compacted" {
			t.Fatalf("a rejected frame appended %s", ev.Type)
		}
	}
	if len(added) != len(bad) {
		t.Fatalf("%d frames appended after the rejections, want %d", len(added), len(bad))
	}

	// One bad event rejects its whole frame.
	before = e.head().Offset
	d.rejected(
		dev("message.created", created(assistantText("ok")), inSession(s), onTurn("main", turn2)),
		dev("message.created", created(assistantText("bad")), inSession(s), onTurn("main", turn)),
	)
	if e.head().Offset != before {
		t.Fatal("a rejected frame was appended in part")
	}

	ok := dev("message.created", created(assistantText("ok")), inSession(s), onTurn("main", turn2))
	d.appended(ok)
	why := d.rejected(ok, dev("message.created", created(assistantText("another")), inSession(s), onTurn("main", turn2)))
	if why != "eventstore: event id reused with a different batch" {
		t.Fatalf("an event sent again with another is rejected with %q", why)
	}
}

func TestRefusedVersion(t *testing.T) {
	for _, version := range []uint32{0, link.ProtocolVersion - 1, link.ProtocolVersion + 1} {
		e := newEnv(t)
		before := e.head()
		h := hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT)
		h.ProtocolVersion = version
		d := e.dial("gw1", h)
		f := d.next(func(*linkv1.GatewayFrame) bool { return true })
		if r := f.GetRefused(); r.GetProtocolVersion() != link.ProtocolVersion || r.GetDaemonRelease().GetVersion() != "0.1.0" || r.GetDaemonRelease().GetUrl() == "" {
			t.Fatalf("version %d: got %v, want Refused with the release to move to", version, f)
		}
		if err := d.ended(); err != nil {
			t.Fatalf("version %d: the stream ended with %v", version, err)
		}
		if after := e.head(); after != before {
			t.Fatalf("version %d: a refused Hello changed the log: %+v to %+v", version, before, after)
		}
	}
}

func TestFencedOldConnection(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	for _, name := range []string{"gw1", "gw2"} {
		e.gatewayWith(name, func(o *link.Options) { o.HeartbeatInterval = time.Hour })
	}

	// A newer Hello on another instance fences the old link, which ends at
	// the signal of the log.
	old, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	cur, _ := e.connect("gw2", hello(e.agent, "inst-2", linkv1.Start_START_CRASH))
	if c := code(old.ended()); c != "Aborted" {
		t.Fatalf("the old link ended with %s, want Aborted", c)
	}

	// So does one on the same instance.
	old = cur
	cur, _ = e.connect("gw2", hello(e.agent, "inst-2", linkv1.Start_START_CRASH))
	if c := code(old.ended()); c != "Aborted" {
		t.Fatalf("the old link of the instance ended with %s, want Aborted", c)
	}

	// A raise whose signal is lost: the next append of the link is refused
	// and ends its stream.
	e.exec(`UPDATE gw_agents SET epoch = epoch + 1 WHERE agent_id = $1`, e.agent)
	before := e.head().Offset
	cur.frame++
	cur.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Append{Append: &linkv1.Append{Frame: cur.frame, Events: []*linkv1.Event{
		dev("session.error.raised", &corev1.EventData{Data: &corev1.EventData_SessionErrorRaised{SessionErrorRaised: &corev1.SessionErrorRaisedData{}}}, inSession(s)),
	}}}})
	if c := code(cur.ended()); c != "Aborted" {
		t.Fatalf("the fenced link ended with %s, want Aborted", c)
	}
	if e.head().Offset != before {
		t.Fatal("a fenced link appended")
	}
}

// A queue may be longer than a frame can be. Each message comes once, in a frame of its own.
func TestALongQueueReachesAConnectedDaemon(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	var want []string
	for range server.MaxMessage>>20 + 2 {
		_, m := e.queueUser(s, strings.Repeat("x", 1<<20))
		want = append(want, m)
	}
	for i, m := range want {
		if to, q := d.queued(); to != s || q.GetMessage().GetId() != m {
			t.Fatalf("message %d: %s got %s, want %s", i, to, q.GetMessage().GetId(), m)
		}
	}
	d.none(changed)
}

// So may what a turn has taken since the agent last did something in it. The next daemon gets that with the turn.
func TestWelcomeHasWhatTheAgentHasNotReactedTo(t *testing.T) {
	e := newEnv(t)
	begun, acted, over := e.createSession(), e.createSession(), e.createSession()
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	want := map[string][]*linkv1.Queued{}
	take := func(s, turn, text string) *linkv1.Event {
		e.queueUser(s, text)
		_, q := d.queued()
		want[s] = append(want[s], q)
		return dev("message.accepted", accepted(q.GetMessage().GetId()), inSession(s), onTurn("main", turn), caused(q.GetEventId()), byActor("user"))
	}
	for s, texts := range map[string]int{begun: server.MaxMessage>>20 + 2, acted: 1, over: 1} {
		turn := ids.New("trn")
		events := []*linkv1.Event{dev("session.turn.started", turnStarted("user", nil), inSession(s), onTurn("main", turn))}
		for range texts {
			events = append(events, take(s, turn, strings.Repeat("x", 1<<20)))
		}
		events[0].Cause = &want[s][0].EventId
		d.appended(events...)
		if s == acted {
			d.appended(dev("message.created", created(assistantText("on it")), inSession(s), onTurn("main", turn)))
			want[s] = nil
			d.appended(take(s, turn, "and the tests"))
		}
		if s == over {
			d.appended(dev("session.turn.ended", turnEnded("failed", ptr("harness_failed")), inSession(s), onTurn("main", turn)))
			want[s] = nil
		}
	}
	d.close()

	d, w := e.connect("gw1", hello(e.agent, "inst-2", linkv1.Start_START_CRASH))
	if len(w.GetSessions()) != len(want) {
		t.Fatalf("the welcome has %d sessions", len(w.GetSessions()))
	}
	for _, st := range w.GetSessions() {
		s, mt := st.GetSessionId(), st.GetMainTurn()
		same := slices.EqualFunc(mt.GetTaken(), want[s], func(a, b *linkv1.Queued) bool { return proto.Equal(a, b) })
		if !same || mt.GetActed() != (s == acted) || len(st.GetQueued()) != 0 || mt.GetOpener() == nil {
			t.Errorf("the turn that %v opened took %d messages, want %d; the agent has acted in it %t; %d messages wait",
				mt.GetOpener(), len(mt.GetTaken()), len(want[s]), mt.GetActed(), len(st.GetQueued()))
		}
	}
	_, m := e.queueUser(begun, "next")
	if _, q := d.queued(); q.GetMessage().GetId() != m {
		t.Errorf("after the welcome came %v, want %s", q, m)
	}
}

// At its next beat a link learns of an epoch that no signal told.
func TestAFencedConnectionEndsWithinABeat(t *testing.T) {
	e := newEnv(t)
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	e.exec(`UPDATE gw_agents SET epoch = epoch + 1 WHERE agent_id = $1`, e.agent)
	if c := code(d.ended()); c != "Aborted" {
		t.Fatalf("the fenced link ended with %s, want Aborted", c)
	}
}

func TestRequestRoutedBetweenInstances(t *testing.T) {
	e := newEnv(t)
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	gw2 := e.gateway("gw2")
	answer := func(query linkv1.Query, reply *linkv1.Reply) {
		t.Helper()
		req := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetRequest() != nil }).GetRequest()
		if req.GetQuery() != query {
			t.Fatalf("request %v", req)
		}
		reply.RequestId = req.GetRequestId()
		d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Reply{Reply: reply}})
	}
	work := make(chan *linkv1.Work, 1)
	go func() {
		w, err := gw2.Work(e.ctx, e.agent, time.Now().Add(wait))
		if err != nil {
			t.Error(err)
		}
		work <- w
	}()
	answer(linkv1.Query_QUERY_WORK, &linkv1.Reply{Outcome: &linkv1.Reply_Result{Result: &linkv1.QueryResult{Result: &linkv1.QueryResult_Work{Work: &linkv1.Work{Hold: true}}}}})
	if w := <-work; !w.GetHold() {
		t.Fatalf("routed reply %v", w)
	}
	checked := make(chan *linkv1.Reply, 1)
	go func() {
		r, err := gw2.CheckCommit(e.ctx, e.agent, &linkv1.CheckCommit{}, time.Now().Add(wait))
		if err != nil {
			t.Error(err)
		}
		checked <- r
	}()
	answer(linkv1.Query_QUERY_CHECK_COMMIT, &linkv1.Reply{Outcome: &linkv1.Reply_Error{Error: &linkv1.CallError{Code: "failed", Message: "boom"}}})
	if r := <-checked; r.GetError().GetCode() != "failed" {
		t.Fatalf("a refusal comes back as %v", r)
	}
}

func TestRequestTimesOutToNull(t *testing.T) {
	e := newEnv(t)
	gw1 := e.gateway("gw1")
	gw2 := e.gateway("gw2")

	// No link yet.
	if r, err := gw1.Work(e.ctx, e.agent, time.Time{}); r != nil || err != nil {
		t.Fatalf("no link: %v %v", r, err)
	}

	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	for _, gw := range []*link.Server{gw1, gw2} {
		start := time.Now()
		r, err := gw.Work(e.ctx, e.agent, time.Now().Add(2*time.Second))
		if r != nil || err != nil {
			t.Fatalf("unanswered request: %v %v", r, err)
		}
		if el := time.Since(start); el < 1950*time.Millisecond || el > wait {
			t.Fatalf("an unanswered request returned after %v", el)
		}
		// The late reply is dropped.
		req := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetRequest() != nil }).GetRequest()
		d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Reply{Reply: &linkv1.Reply{RequestId: req.GetRequestId()}}})
	}
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})

	// A disconnected link answers null at once.
	d.close()
	waitFor(t, func() bool {
		var disconnected bool
		e.db.Pool.QueryRow(e.ctx, `SELECT disconnected_since IS NOT NULL FROM gw_links WHERE agent_id = $1`, e.agent).Scan(&disconnected)
		return disconnected
	})
	if r, err := gw2.Work(e.ctx, e.agent, time.Time{}); r != nil || err != nil {
		t.Fatalf("disconnected: %v %v", r, err)
	}
}

func TestHangDetection(t *testing.T) {
	e := newEnv(t)
	gw := e.gateway("gw1")
	started := e.clock.Now()
	awake := []*svcv1.AwakeSandbox{{AgentId: e.agent, StartedAt: timestamppb.New(started)}}
	hung := func() []link.Hung {
		h, err := gw.Hung(e.ctx, awake, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if h, err := gw.Hung(e.ctx, nil, time.Time{}); err != nil || len(h) != 0 {
		t.Fatalf("no awake sandbox: %v %v", h, err)
	}

	// A daemon that never connected is disconnected since its sandbox
	// started.
	e.clock.Advance(5 * time.Minute)
	if h := hung(); len(h) != 0 {
		t.Fatalf("a daemon not connected for 5 minutes is hung: %v", h)
	}
	e.clock.Advance(time.Second)
	if h := hung(); len(h) != 1 || h[0].Reason != "disconnected" || !h[0].Since.Equal(started) {
		t.Fatalf("hung %v, want disconnected since %v", h, started)
	}

	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	if h := hung(); len(h) != 0 {
		t.Fatalf("a fresh link is hung: %v", h)
	}

	// Frames of every kind keep the link heard: a daemon that has much to
	// send says nothing else for a long time.
	var heardAt time.Time
	for _, f := range []*linkv1.DaemonFrame{
		{Frame: &linkv1.DaemonFrame_Reply{Reply: &linkv1.Reply{}}},
		{Frame: &linkv1.DaemonFrame_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}},
	} {
		e.clock.Advance(90 * time.Second)
		d.send(f)
		heardAt = e.clock.Now()
		waitFor(t, func() bool {
			var last time.Time
			e.db.Pool.QueryRow(e.ctx, `SELECT last_heard FROM gw_links WHERE agent_id = $1`, e.agent).Scan(&last)
			return last.Equal(heardAt)
		})
	}
	e.clock.Advance(90 * time.Second)
	if h := hung(); len(h) != 0 {
		t.Fatalf("a link heard 90 s ago is hung: %v", h)
	}
	e.clock.Advance(31 * time.Second)
	if h := hung(); len(h) != 1 || h[0].AgentID != e.agent || h[0].Reason != "silent" || !h[0].Since.Equal(heardAt) {
		t.Fatalf("hung %v, want silent since %v", h, heardAt)
	}

	// The gateway's sleep decision is no input: only the runtime's list is.
	e.setPaused(true)
	if h := hung(); len(h) != 1 {
		t.Fatalf("a paused agent the runtime holds awake is not checked: %v", h)
	}
	e.setPaused(false)

	// A link that closes is disconnected since then.
	d.close()
	closedAt := e.clock.Now()
	waitFor(t, func() bool {
		h := hung()
		return len(h) == 0 || h[0].Reason == "disconnected"
	})
	e.clock.Advance(4 * time.Minute)
	if h := hung(); len(h) != 0 {
		t.Fatalf("disconnected for 4 minutes is hung: %v", h)
	}
	e.clock.Advance(61 * time.Second)
	if h := hung(); len(h) != 1 || h[0].Reason != "disconnected" || !h[0].Since.Equal(closedAt) {
		t.Fatalf("hung %v, want disconnected since %v", h, closedAt)
	}

	// A sandbox started again after the link went quiet gives its daemon
	// the threshold from then: a wake, a reboot or a resume.
	restarted := e.clock.Now()
	awake[0].StartedAt = timestamppb.New(restarted)
	if h := hung(); len(h) != 0 {
		t.Fatalf("a sandbox just started: %v", h)
	}
	e.clock.Advance(5*time.Minute + time.Second)
	if h := hung(); len(h) != 1 || h[0].Reason != "disconnected" || !h[0].Since.Equal(restarted) {
		t.Fatalf("hung %v, want disconnected since %v", h, restarted)
	}

	// Hello clears it.
	e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	if h := hung(); len(h) != 0 {
		t.Fatalf("after Hello: %v", h)
	}
}

func TestDeliveryPausedHoldsFrames(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	e.setPaused(true)
	_, m := e.queueUser(s, "while pausing")
	d.none(changed)
	d.close()

	_, w := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	if q := w.GetSessions()[0].GetQueued(); len(q) != 1 || q[0].GetMessage().GetId() != m {
		t.Fatalf("welcome queued %v", q)
	}
	var paused bool
	e.db.Pool.QueryRow(e.ctx, `SELECT delivery_paused FROM gw_agent_lifecycle WHERE agent_id = $1`, e.agent).Scan(&paused)
	if paused {
		t.Fatal("Hello did not clear delivery_paused")
	}
}

func TestHelloForAnUnknownAgent(t *testing.T) {
	e := newEnv(t)
	unknown := ids.New("agt")
	e.gatewayWith("gw1", func(o *link.Options) {
		o.Identify = func(context.Context) (string, error) { return unknown, nil }
	})
	d := e.dial("gw1", hello(unknown, "inst-1", linkv1.Start_START_FIRST_BOOT))
	if c := code(d.ended()); c != "NotFound" {
		t.Fatalf("Hello for an unknown agent ended with %s", c)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A NUL in a value the projection writes does not poison the link: in
// data it is stored replaced, as the log stores it; in the envelope the
// frame is rejected; either way the next frame goes through.
func TestNULInAProjectedValue(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	q, m := e.queueUser(s, "work")
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	d.appended(dev("session.thread.started", threadStarted("main", ptr("hs\x00x")), inSession(s), func(ev *linkv1.Event) { ev.ThreadId = ptr("main") }))
	d.rejected(dev("session.error.raised", &corev1.EventData{Data: &corev1.EventData_SessionErrorRaised{SessionErrorRaised: &corev1.SessionErrorRaisedData{}}}, inSession(s), onTurn("main\x00", ids.New("trn"))))
	d.openTurn(s, q, m)
}

func TestNoCredentialCheckRefusesEveryStream(t *testing.T) {
	e := newEnv(t)
	e.gatewayWith("gw1", func(o *link.Options) { o.Identify = nil })
	before := e.head()
	d := e.dial("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	if c := code(d.ended()); c != "Unauthenticated" {
		t.Fatalf("ended with %s, want Unauthenticated", c)
	}
	if after := e.head(); after != before {
		t.Fatalf("an unchecked Hello changed the log: %+v to %+v", before, after)
	}
}

func TestMalformedHelloFencesNothing(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	before := e.head()
	bad := e.dial("gw1", hello(e.agent, "inst-2", linkv1.Start_START_UNSPECIFIED))
	if c := code(bad.ended()); c != "InvalidArgument" {
		t.Fatalf("ended with %s, want InvalidArgument", c)
	}
	if after := e.head(); after != before {
		t.Fatalf("a malformed Hello changed the log: %+v to %+v", before, after)
	}
	d.appended(dev("session.error.raised", &corev1.EventData{Data: &corev1.EventData_SessionErrorRaised{SessionErrorRaised: &corev1.SessionErrorRaisedData{}}}, inSession(s)))
}

// The process after a crash can start a turn on a thread whose turn the
// hello ended.
func TestChildTurnAfterACrash(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d1, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	d1.appended(dev("session.thread.started", threadStarted("subagent", nil), inSession(s), onTurn("sub_1", "trn_c1")))
	d1.appended(dev("session.turn.started", turnStarted("user", nil), inSession(s), onTurn("sub_1", "trn_c1")))
	d1.close()

	d2, _ := e.connect("gw1", hello(e.agent, "inst-2", linkv1.Start_START_CRASH))
	d2.appended(dev("session.turn.started", turnStarted("user", nil), inSession(s), onTurn("sub_1", "trn_c2")))
	d2.appended(dev("message.created", created(assistantText("x")), inSession(s), onTurn("sub_1", "trn_c2")))
	if r := d2.rejected(dev("message.created", created(assistantText("x")), inSession(s), onTurn("sub_1", "trn_c1"))); r != "turn trn_c1 is not open on thread sub_1" {
		t.Fatalf("rejection %q, want the refusal's reason alone", r)
	}
}

// The process after a planned restart may use a thread's id again:
// starting the thread, or a turn on it, is accepted.
func TestReusedChildThreadAfterARestart(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d1, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	for _, th := range []string{"sub_1", "sub_2"} {
		d1.appended(dev("session.thread.started", threadStarted("subagent", nil), inSession(s), onTurn(th, "trn_"+th+"_old")))
		d1.appended(dev("session.turn.started", turnStarted("user", nil), inSession(s), onTurn(th, "trn_"+th+"_old")))
	}
	d1.close()
	before := e.head().Offset

	d2, _ := e.connect("gw1", hello(e.agent, "inst-2", linkv1.Start_START_RESTART))
	if added := types(e.events(before)); !slices.Equal(added, []string{"session.thread.killed", "session.thread.killed"}) {
		t.Fatalf("Hello after a restart with no open main turn appended %v", added)
	}
	d2.appended(dev("session.thread.started", threadStarted("subagent", nil), inSession(s), onTurn("sub_1", "trn_sub_1_new")))
	d2.appended(dev("session.turn.started", turnStarted("user", nil), inSession(s), onTurn("sub_1", "trn_sub_1_new")))
	d2.appended(dev("message.created", created(assistantText("x")), inSession(s), onTurn("sub_1", "trn_sub_1_new")))
	d2.rejected(dev("message.created", created(assistantText("x")), inSession(s), onTurn("sub_1", "trn_sub_1_old")))

	d2.appended(dev("session.turn.started", turnStarted("user", nil), inSession(s), onTurn("sub_2", "trn_sub_2_new")))
	d2.appended(dev("message.created", created(assistantText("x")), inSession(s), onTurn("sub_2", "trn_sub_2_new")))
}

// Changes that land together reach the daemon as one frame, caused by the
// last of them and carrying the layers after it.
func TestSupersededChangesSendTheLatest(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	mode := func(from *string, to string) *corev1.Event {
		return e.apiEvent("session.config.updated", &s, &corev1.EventData{Data: &corev1.EventData_SessionConfigUpdated{SessionConfigUpdated: &corev1.SessionConfigUpdatedData{
			From: &corev1.LayerConfig{PermissionMode: from}, To: &corev1.LayerConfig{PermissionMode: &to},
		}}})
	}
	s1, s2 := mode(nil, "auto"), mode(ptr("auto"), "plan")
	c1, c2 := e.commit("c2", "claude-haiku-5"), e.commit("c3", "claude-sonnet-5-5")
	e.apiAppend(s1, c1, s2, c2)

	st := d.next(changed).GetSessionChanged()
	if st.GetConfigCause() != s2.Id || st.GetSession().GetConfig().GetPermissionMode() != "plan" {
		t.Fatalf("session settings %v, want caused by %s", st, s2.Id)
	}
	l := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetAgentLive() != nil }).GetAgentLive()
	if l.GetCause() != c2.Id || l.GetLive().GetCommit() != "c3" {
		t.Fatalf("the live version %v, want caused by %s", l, c2.Id)
	}
	d.none(func(f *linkv1.GatewayFrame) bool { return changed(f) || f.GetAgentLive() != nil })
}

// The switch, the last good version and a new template version change without
// a commit, so the frame has no cause.
func TestWhatChangesWithoutACommitIsSentWithoutACause(t *testing.T) {
	e := newEnv(t)
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	for name, change := range map[string]func(*linkv1.AgentLive){
		"the switch":             func(l *linkv1.AgentLive) { l.SelfEdit = false },
		"the last good version":  func(l *linkv1.AgentLive) { l.LastGood = proto.CloneOf(l.GetLive()) },
		"a new template version": func(l *linkv1.AgentLive) { l.Template = &linkv1.AgentTemplate{Name: "support", Version: 1, Latest: 2} },
	} {
		want := proto.CloneOf(e.dir.live)
		change(want)
		e.dir.set(want)
		e.db.AgentChanged(t, e.agent)
		if got := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetAgentLive() != nil }).GetAgentLive(); !proto.Equal(got, want) {
			t.Errorf("%s: the daemon is sent %v, want %v", name, got, want)
		}
	}
	e.db.AgentChanged(t, e.agent)
	d.none(func(f *linkv1.GatewayFrame) bool { return f.GetAgentLive() != nil })
	e.dir.mu.Lock()
	defer e.dir.mu.Unlock()
	if e.dir.isolation != "repeatable read" {
		t.Errorf("a commit can come between the live version of a frame and its packs: %s", e.dir.isolation)
	}
}

func TestTheTemplateIsFollowedWhileADaemonIsConnected(t *testing.T) {
	e := newEnv(t)
	e.dir.followed = make(chan string)
	e.gatewayWith("gw1", func(o *link.Options) { o.HeartbeatInterval = time.Hour })
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	if got := <-e.dir.followed; got != e.agent {
		t.Fatalf("the template of %q is followed, want %s", got, e.agent)
	}
	want := proto.CloneOf(e.dir.live)
	want.Template = &linkv1.AgentTemplate{Name: "support", Version: 1, Latest: 2}
	want.Packs++
	e.dir.set(want)
	e.apiAppend(e.apiEvent("agent.template.available", nil, &corev1.EventData{Data: &corev1.EventData_AgentTemplateAvailable{
		AgentTemplateAvailable: &corev1.AgentTemplateAvailableData{Version: 2, Commit: "t2"}}}))
	if got := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetAgentLive() != nil }).GetAgentLive(); !proto.Equal(got, want) {
		t.Errorf("the daemon is sent %v, want %v", got, want)
	}
	d.close()
	if got := <-e.dir.followed; got != "" {
		t.Errorf("then the template of %q is followed", got)
	}
}
