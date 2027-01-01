// SPDX-License-Identifier: AGPL-3.0-only

package projection_test

import (
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
)

func TestChildrenEndedByAnAgentKillInterruptKeepTheKillReason(t *testing.T) {
	h := newHarness(t)
	const s = "ses_kill"
	h.append(h.ev("agent.lifecycle.created", created(1)))
	h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session(s), actor("user")))
	h.append(h.ev("session.thread.started", &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{
		Kind: "main", HarnessSessionId: ptr("hs_1")}}}, session(s), turn("main", "")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("main", "trn_main"), actor("user")))
	kill := h.ev("agent.daemon.upgraded", &corev1.EventData{Data: &corev1.EventData_AgentDaemonUpgraded{AgentDaemonUpgraded: &corev1.AgentDaemonUpgradedData{From: "1", To: "2"}}})
	h.append(kill)
	h.append(h.ev("session.thread.started", &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{
		Kind: "subagent", ParentThreadId: proto.String("main"), HarnessSessionId: ptr("hs_2")}}}, session(s), turn("thr_sub", "")))
	h.append(h.ev("session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{
		Triggers: []*corev1.Trigger{}}}}, session(s), turn("thr_sub", "trn_sub")))
	h.append(h.ev("session.task.started", &corev1.EventData{Data: &corev1.EventData_SessionTaskStarted{SessionTaskStarted: &corev1.SessionTaskStartedData{
		TaskId: "task_1", Kind: "shell", Command: proto.String("npm test")}}}, session(s), turn("main", "trn_main")))
	h.append(h.ev("session.turn.ended", turnEnded("interrupted", ptr("user_interrupt")), session(s), turn("main", "trn_main"), cause(kill.Id)))

	check := func(path string) {
		t.Helper()
		f := h.dbFold(s)
		main, _ := f.Turn("trn_main")
		sub, _ := f.Turn("trn_sub")
		th, _ := f.Thread("thr_sub")
		tk, _ := f.Task("task_1")
		for _, c := range []struct {
			what, state, reason, wantState, wantReason string
		}{
			{"main turn", main.GetState(), main.GetReason(), "interrupted", "user_interrupt"},
			{"subagent turn", sub.GetState(), sub.GetReason(), "killed", "daemon_update"},
			{"subagent thread", th.GetState(), th.GetReason(), "killed", "daemon_update"},
			{"task", tk.GetState(), tk.GetReason(), "killed", "daemon_update"},
		} {
			if c.state != c.wantState || c.reason != c.wantReason {
				t.Errorf("%s path: %s = %s/%q, want %s/%s", path, c.what, c.state, c.reason, c.wantState, c.wantReason)
			}
		}
	}
	check("append")
	h.bothPaths(s)
	check("rebuild")
}
