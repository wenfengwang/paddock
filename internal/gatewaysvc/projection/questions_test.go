// SPDX-License-Identifier: AGPL-3.0-only

package projection_test

import (
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
)

func asked(ids ...string) *corev1.EventData {
	d := &corev1.SessionQuestionAskedData{}
	for _, id := range ids {
		d.Questions = append(d.Questions, &corev1.Question{Id: id, Prompt: "?"})
	}
	return &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{SessionQuestionAsked: d}}
}

func answer(question, by string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionQuestionAnswered{SessionQuestionAnswered: &corev1.SessionQuestionAnsweredData{
		QuestionId: question, By: by, Answers: map[string]*corev1.QuestionAnswer{"a": {OptionIds: []string{}}},
	}}}
}

func TestQuestions(t *testing.T) {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", created(1), actor("user")))
	h.append(h.ev("session.lifecycle.created", &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{
		Harness: "codex", Config: &corev1.LayerConfig{AskUserTimeout: ptr(int64(90))}, Metadata: &structpb.Struct{}}}}, session("ses_1"), actor("user")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session("ses_1"), turn("main", "trn_1")))

	h.refused(h.ev("session.question.asked", asked("a"), session("ses_1")))
	h.refused(h.ev("session.question.asked", asked(), session("ses_1"), turn("main", "trn_1")))
	h.refused(h.ev("session.question.asked", asked("a", "a"), session("ses_1"), turn("main", "trn_1")))
	h.refused(h.ev("session.question.asked", asked("a"), session("ses_1"), turn("main", "trn_9")))

	q1 := h.ev("session.question.asked", asked("a"), session("ses_1"), turn("main", "trn_1"), actor("agent"))
	h.append(q1)
	if got := h.row(`SELECT args->>'timeoutAt' FROM river_job WHERE kind = 'question_timeout' AND args->>'questionId' = $1`, q1.Id); got != h.clock.Add(90*time.Second).Format(time.RFC3339) {
		t.Fatalf("times out at %s, want the session's askUserTimeout after %s", got, q1.OccurredAt)
	}
	h.refused(h.ev("session.question.answered", answer(q1.Id, "user"), session("ses_1")))
	h.refused(h.ev("session.question.answered", answer(q1.Id, "nobody"), session("ses_1"), turn("main", "trn_1")))
	h.refused(h.ev("session.question.answered", answer("evt_none", "user"), session("ses_1"), turn("main", "trn_1")))
	h.append(h.ev("session.question.answered", answer(q1.Id, "user"), session("ses_1"), turn("main", "trn_1"), actor("user")))
	h.refused(h.ev("session.question.answered", answer(q1.Id, "dismissed"), session("ses_1"), turn("main", "trn_1"), actor("user")))
	if got := h.pending("ses_1"); got != "" {
		t.Fatalf("pending %s", got)
	}

	h.append(h.ev("session.thread.started", child(), session("ses_1"), turn("sub-1", "trn_1")))
	h.append(h.ev("session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{}}},
		session("ses_1"), turn("sub-1", "trn_c")))
	asks := h.ev("session.question.asked", asked("a"), session("ses_1"), turn("sub-1", "trn_c"), actor("agent"))
	q2 := h.ev("session.question.asked", asked("a"), session("ses_1"), turn("main", "trn_1"), actor("agent"))
	h.append(asks, q2)
	if got := h.pending("ses_1"); got != asks.Id+"@sub-1,"+q2.Id+"@main" {
		t.Fatalf("pending %s, want both in the order asked", got)
	}
	h.append(h.ev("agent.sandbox.lost", &corev1.EventData{Data: &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{Message: "gone"}}}))
	if got := h.pending("ses_1"); got != q2.Id+"@main" {
		t.Fatalf("pending %s: a cleared child turn keeps its question", got)
	}
	h.append(h.ev("session.turn.ended", turnEnded("interrupted", ptr("sandbox_lost")), session("ses_1"), turn("main", "trn_1")))
	for _, id := range []string{q1.Id, asks.Id, q2.Id} {
		if q, err := projection.PendingQuestion(h.ctx, h.db.Pool, "ses_1", id); err != nil || q != nil {
			t.Fatalf("a question is left after the turn ended: %v, %v", q, err)
		}
	}
}

func TestAgentMetadataIsMerged(t *testing.T) {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{
		Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{"a": structpb.NewNumberValue(1)}}}}}, actor("user")))
	h.append(h.ev("agent.metadata.updated", &corev1.EventData{Data: &corev1.EventData_AgentMetadataUpdated{AgentMetadataUpdated: &corev1.AgentMetadataUpdatedData{
		Changes: map[string]*corev1.FieldChange{"a": {From: structpb.NewNumberValue(1), To: structpb.NewNullValue()}, "b": {From: structpb.NewNullValue(), To: structpb.NewStringValue("x")}},
	}}}, actor("user")))
	if got := h.row(`SELECT metadata::text FROM gw_agent_state WHERE agent_id = $1`, h.agent); got != `{"b": "x"}` {
		t.Fatalf("metadata %s", got)
	}
}
