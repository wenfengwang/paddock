// SPDX-License-Identifier: AGPL-3.0-only

package projection_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
)

type countingTx struct {
	pgx.Tx
	n int
}

func (c *countingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.n++
	return c.Tx.Query(ctx, sql, args...)
}

func (c *countingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.n++
	return c.Tx.QueryRow(ctx, sql, args...)
}

func (c *countingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.n++
	return c.Tx.Exec(ctx, sql, args...)
}

func (c *countingTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	c.n++
	return c.Tx.SendBatch(ctx, b)
}

func (h *harness) roundTrips(events ...*corev1.Event) int {
	h.t.Helper()
	c := &countingTx{}
	log := h.db.Store(eventstore.Options{}, func(ctx context.Context, tx *eventstore.Tx, events []*corev1.Event) error {
		c.Tx, tx.Tx.Tx = tx.Tx.Tx, c
		return projection.Apply(ctx, tx, events)
	}).Log(h.agent)
	storetest.Append(h.t, log, events...)
	return c.n
}

func TestAppendSharesAgentStateAndBatchesActivity(t *testing.T) {
	h := newHarness(t)
	const s = "ses_batch"
	h.append(h.ev("agent.lifecycle.created", created(1)), h.ev("session.lifecycle.created", sessionCreated(nil, nil), session(s)))
	msg := h.ev("message.queued", queued(userText("msg_1", "hello")), session(s))
	start := h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("main", "trn_1"))
	if got := h.roundTrips(msg, start); got > 8 {
		t.Errorf("queue and start took %d round trips, want at most 8", got)
	}
	if got := h.row(`SELECT (a.activity_at = $2 AND s.last_activity_at = $3 AND s.last_seq = 4)::text
FROM gw_sessions s JOIN gw_agent_state a USING (agent_id) WHERE session_id = $1`, s, start.OccurredAt, start.RecordedAt); got != "true" {
		t.Errorf("agent and session activity did not advance together")
	}
}

func TestAppendSeesAgentChangesWithinTheBatch(t *testing.T) {
	h := newHarness(t)
	set := func(key string) *corev1.Event {
		return h.ev("agent.metadata.updated", &corev1.EventData{Data: &corev1.EventData_AgentMetadataUpdated{AgentMetadataUpdated: &corev1.AgentMetadataUpdatedData{
			Changes: map[string]*corev1.FieldChange{key: {To: structpb.NewNumberValue(1)}}}}})
	}
	h.append(h.ev("agent.lifecycle.created", created(1)), set("a"), set("b"))
	if got := h.row(`SELECT metadata::text FROM gw_agent_state WHERE agent_id = $1`, h.agent); got != `{"a": 1, "b": 1}` {
		t.Errorf("metadata = %s", got)
	}
	h.refused(h.ev("agent.lifecycle.deleted", empty("agent.lifecycle.deleted")), h.ev("session.lifecycle.created", sessionCreated(nil, nil), session("ses_late")))
}

func agentEventTrips(t *testing.T, sessions int) map[string]int {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", created(1)))
	for i := range sessions {
		s := fmt.Sprintf("ses_fan_%03d", i)
		h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session(s), actor("user")))
		h.append(h.ev("session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{
			Origin: proto.String("harness")}}}, session(s), turn("main", "trn_"+s)))
	}
	return map[string]int{
		"agent.metadata.updated": h.roundTrips(h.ev("agent.metadata.updated", &corev1.EventData{Data: &corev1.EventData_AgentMetadataUpdated{AgentMetadataUpdated: &corev1.AgentMetadataUpdatedData{
			Changes: map[string]*corev1.FieldChange{"n": {To: structpb.NewNumberValue(1)}}}}})),
		"agent.daemon.upgraded": h.roundTrips(h.ev("agent.daemon.upgraded", &corev1.EventData{Data: &corev1.EventData_AgentDaemonUpgraded{AgentDaemonUpgraded: &corev1.AgentDaemonUpgradedData{
			From: "0.1.6", To: "0.1.7"}}})),
		"agent.commit.accepted": h.roundTrips(h.ev("agent.commit.accepted", &corev1.EventData{Data: &corev1.EventData_AgentCommitAccepted{AgentCommitAccepted: &corev1.AgentCommitAcceptedData{
			Commit: "d133041e0c2f7f1f4d0a4bb6f0dd2d1f3f5f1a5e", Message: "Answer in Spanish", Files: []string{"AGENTS.md"}, Author: &corev1.CommitAuthor{Kind: "developer"}}}})),
		"agent.sandbox.slept": h.roundTrips(h.ev("agent.sandbox.slept", &corev1.EventData{Data: &corev1.EventData_AgentSandboxSlept{AgentSandboxSlept: &corev1.AgentSandboxSleptData{}}})),
	}
}

func TestAnAgentEventsRoundTripsDoNotGrowWithItsSessions(t *testing.T) {
	few, many := agentEventTrips(t, 3), agentEventTrips(t, 500)
	for typ, n := range many {
		if n != few[typ] {
			t.Errorf("%s: %d round trips at 3 sessions, %d at 30", typ, few[typ], n)
		}
	}
}
