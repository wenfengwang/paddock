// SPDX-License-Identifier: AGPL-3.0-only

package projection_test

import (
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
)

func threadKilled() *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionThreadKilled{SessionThreadKilled: &corev1.SessionThreadKilledData{Reason: "not_running"}}}
}

func taskKilled(id string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionTaskKilled{SessionTaskKilled: &corev1.SessionTaskKilledData{TaskId: id, Reason: "not_running"}}}
}

func (h *harness) killScene(s string) {
	h.t.Helper()
	h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session(s), actor("user")))
	h.append(h.ev("session.thread.started", &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{
		Kind: "subagent", ParentThreadId: ptr("main")}}}, session(s), turn("sub_1", "")))
	h.append(h.ev("session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{}}},
		session(s), turn("sub_1", "trn_s1"), actor("agent")))
	h.append(h.ev("session.task.started", &corev1.EventData{Data: &corev1.EventData_SessionTaskStarted{SessionTaskStarted: &corev1.SessionTaskStartedData{
		TaskId: "bash_1", Kind: "shell"}}}, session(s), func(e *corev1.Event) { th := "main"; e.ThreadId = &th }, actor("agent")))
}

func TestKilledEventsAreNotActivity(t *testing.T) {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", created(1)))
	if _, err := h.db.Pool.Exec(h.ctx, `INSERT INTO gw_agent_projects (agent_id, project_id) VALUES ($1, 'prj_killed')`, h.agent); err != nil {
		t.Fatal(err)
	}
	s := "ses_killed"
	h.killScene(s)
	activity := func() string {
		return h.row(`SELECT s.last_activity_at::text || ' ' || a.activity_at::text
FROM gw_sessions s JOIN gw_agent_state a ON a.agent_id = s.agent_id WHERE s.session_id = $1`, s)
	}
	before := activity()
	changed := h.row(`SELECT last_seq::text FROM gw_sessions WHERE session_id = $1`, s)

	h.clock = h.clock.Add(time.Hour)
	h.append(h.ev("session.thread.killed", threadKilled(), session(s), turn("sub_1", "trn_s1")))
	h.append(h.ev("session.task.killed", taskKilled("bash_1"), session(s), func(e *corev1.Event) { th := "main"; e.ThreadId = &th }))
	if after := activity(); after != before {
		t.Fatalf("the kills moved the activity: %s, before %s", after, before)
	}
	if now := h.row(`SELECT last_seq::text FROM gw_sessions WHERE session_id = $1`, s); now == changed {
		t.Fatalf("the kills left the session's last_seq at %s", now)
	}
	if projection.ResetsQuietClock("session.thread.killed") || projection.ResetsQuietClock("session.task.killed") {
		t.Fatal("a kill resets the agent's quiet clock")
	}
}

func TestKilledEventsNeedALiveSession(t *testing.T) {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", created(1)))
	h.refused(h.ev("session.thread.killed", threadKilled(), session("ses_unknown"), turn("sub_1", "trn_s1")))
	s := "ses_gone"
	h.killScene(s)
	h.append(h.ev("session.lifecycle.deleted", empty("session.lifecycle.deleted"), session(s), actor("user")))
	h.refused(h.ev("session.thread.killed", threadKilled(), session(s), turn("sub_1", "trn_s1")))
	h.refused(h.ev("session.task.killed", taskKilled("bash_1"), session(s)))
}

func TestKilledEventsLeaveTheChildTurnOpen(t *testing.T) {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", created(1)))
	s := "ses_child"
	h.killScene(s)
	h.append(h.ev("session.thread.killed", threadKilled(), session(s), turn("sub_1", "trn_s1")))
	h.append(h.ev("session.turn.ended", &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "completed"}}},
		session(s), turn("sub_1", "trn_s1"), actor("agent")))
}
