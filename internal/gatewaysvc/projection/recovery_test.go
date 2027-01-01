// SPDX-License-Identifier: AGPL-3.0-only

package projection_test

import (
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
)

// TestTheStopOfAMainTurn: a turn that a stop has reached ends as stopped, whoever has to write its end. A daemon reads
// that stop in its Welcome; the gateway, when no daemon can come back, also counts one that nobody has accepted yet.
func TestTheStopOfAMainTurn(t *testing.T) {
	const s = "ses_1"
	type log struct {
		*harness
		queued, taken map[string]string
	}
	queue := func(l log, id string, target *corev1.StopContent) {
		e := l.ev("message.queued", queued(&corev1.Message{Id: id, Kind: "user.stop", Content: &corev1.Message_Stop{Stop: target}}), session(s), actor("user"))
		l.append(e)
		l.queued[id] = e.Id
	}
	take := func(l log, id string) {
		e := l.ev("message.accepted", accepted(id), session(s), cause(l.queued[id]), actor("user"))
		e.ThreadId = ptr("main")
		if l.running(s) {
			e.TurnId = ptr("trn_1")
		}
		l.append(e)
		l.taken[id] = e.Id
	}
	begin := func(l log) {
		l.append(l.ev("session.turn.started", turnStarted("user", nil), session(s), turn("main", "trn_1")))
	}
	end := func(l log, outcome string, reason *string) string {
		e := l.ev("session.turn.ended", turnEnded(outcome, reason), session(s), turn("main", "trn_1"))
		l.append(e)
		return e.Id
	}
	all := &corev1.StopContent{}
	for _, tc := range []struct {
		name string
		do   func(l log)
		// The stop that the Welcome names, and the one that the gateway's own end of the open turn takes.
		welcome, open func(l log) string
	}{
		{name: "none", do: begin},
		{name: "accepted", do: func(l log) { begin(l); queue(l, "msg_1", all); take(l, "msg_1") },
			welcome: func(l log) string { return l.taken["msg_1"] }, open: func(l log) string { return l.taken["msg_1"] }},
		{name: "two accepted", do: func(l log) {
			begin(l)
			queue(l, "msg_1", all)
			queue(l, "msg_2", all)
			take(l, "msg_1")
			take(l, "msg_2")
		}, welcome: func(l log) string { return l.taken["msg_1"] }, open: func(l log) string { return l.taken["msg_1"] }},
		{name: "still queued", do: func(l log) { begin(l); queue(l, "msg_1", all) },
			open: func(l log) string { return l.queued["msg_1"] }},
		{name: "one accepted before the turn", do: func(l log) { queue(l, "msg_1", all); take(l, "msg_1"); begin(l) }},
		{name: "of a subagent and of a task", do: func(l log) {
			begin(l)
			queue(l, "msg_1", &corev1.StopContent{ThreadId: ptr("sub_1")})
			queue(l, "msg_2", &corev1.StopContent{TaskId: ptr("bash_1")})
			take(l, "msg_1")
		}},
		{name: "accepted after the cut", do: func(l log) {
			begin(l)
			end(l, "interrupted", ptr("cold_boot"))
			queue(l, "msg_1", all)
			take(l, "msg_1")
		}, welcome: func(l log) string { return l.taken["msg_1"] }},
		{name: "accepted, and the turn completed", do: func(l log) { begin(l); queue(l, "msg_1", all); take(l, "msg_1"); end(l, "completed", nil) }},
		{name: "accepted, and the turn went on", do: func(l log) {
			begin(l)
			queue(l, "msg_1", all)
			take(l, "msg_1")
			cut := end(l, "interrupted", ptr("daemon_update"))
			l.append(l.ev("message.queued", queued(notice("msg_n", "interrupted")), session(s), cause(cut)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := log{newHarness(t), map[string]string{}, map[string]string{}}
			l.append(l.ev("agent.lifecycle.created", created(1), actor("user")), l.ev("session.lifecycle.created", sessionCreated(nil, nil), session(s), actor("user")))
			tc.do(l)
			var welcome, open string
			if tc.welcome != nil {
				welcome = tc.welcome(l)
			}
			if tc.open != nil {
				open = tc.open(l)
			}
			st, err := projection.SessionState(l.ctx, l.db.Pool, s, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := st.GetMainTurn().GetStop(); got.GetEventId() != welcome || welcome != "" && got.GetActor().GetKind() != "user" {
				t.Errorf("the Welcome's stop is %v, want %q", got, welcome)
			}
			turns, err := projection.OpenMainTurns(l.ctx, l.db.Pool, l.agent)
			if err != nil {
				t.Fatal(err)
			}
			if st.GetMainTurn().GetEnd() != nil {
				if len(turns) != 0 {
					t.Fatalf("an ended turn is open: %v", turns)
				}
				return
			}
			if len(turns) != 1 || turns[0].TurnID != "trn_1" || turns[0].Stop.GetEventId() != open {
				t.Fatalf("open turns %v, want trn_1 with the stop %q", turns, open)
			}
		})
	}
}
