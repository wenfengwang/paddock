// SPDX-License-Identifier: AGPL-3.0-only

package projection

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/configmerge"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
)

const MainThread = "main"

const ReasonSessionDeleted = "session_deleted"

var ErrRefused = errors.New("projection: event refused")

type RefusedError struct {
	Index   int
	EventID string
	Type    string
	Reason  string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("projection: event %d (%s %s) refused: %s", e.Index, e.Type, e.EventID, e.Reason)
}

func (e *RefusedError) Is(target error) bool { return target == ErrRefused }

func (e *RefusedError) GRPCStatus() *status.Status {
	return status.New(codes.FailedPrecondition, e.Error())
}

type refusal string

func (r refusal) Error() string { return string(r) }

func refuse(format string, args ...any) error { return refusal(fmt.Sprintf(format, args...)) }

// Apply is the store's hook that writes what follows from events, and refuses those that contradict what is there.
func Apply(ctx context.Context, tx *eventstore.Tx, events []*corev1.Event) error {
	p := &projector{tx: tx, agentID: tx.AgentID, created: map[string]string{}}
	if err := p.load(ctx, events); err != nil {
		return err
	}
	var ends []eventstore.LiveEnd
	for i, e := range events {
		err := p.project(ctx, e)
		var r refusal
		switch {
		case errors.As(err, &r):
			return &RefusedError{Index: i, EventID: e.Id, Type: e.Type, Reason: string(r)}
		case err != nil:
			return fmt.Errorf("projection: event %d (%s %s): %w", i, e.Type, e.Id, err)
		}
		ends = append(ends, liveEnds(e)...)
	}
	if err := p.store(ctx); err != nil {
		return err
	}
	return tx.EndLive(ctx, ends)
}

func liveEnds(e *corev1.Event) []eventstore.LiveEnd {
	session, thread := e.GetSessionId(), e.GetThreadId()
	switch e.GetType() {
	case "message.created":
		var ends []eventstore.LiveEnd
		m := e.GetData().GetMessageCreated().GetMessage()
		for _, key := range []string{m.GetId(), m.GetReplyTo().GetMessageId()} {
			if key != "" {
				ends = append(ends, eventstore.LiveEnd{Key: key})
			}
		}
		return ends
	case "session.turn.ended":
		switch {
		case thread != MainThread:
			return []eventstore.LiveEnd{{SessionID: session, ThreadID: thread}}
		case e.GetData().GetSessionTurnEnded().GetOutcome() == "interrupted":
			return []eventstore.LiveEnd{{SessionID: session}}
		}
		return []eventstore.LiveEnd{{SessionID: session, TurnID: e.GetTurnId()}}
	case "session.thread.started", "session.thread.ended", "session.turn.started":
		if thread != MainThread {
			return []eventstore.LiveEnd{{SessionID: session, ThreadID: thread}}
		}
	case "session.lifecycle.deleted":
		return []eventstore.LiveEnd{{SessionID: session}}
	case "agent.daemon.upgraded", "agent.sandbox.rebooted", "agent.sandbox.lost", "agent.sandbox.recreated", "agent.sandbox.rolled_back":
		return []eventstore.LiveEnd{{}}
	}
	return nil
}

func Purge(ctx context.Context, tx pgx.Tx, agentID string) error {
	return purge(ctx, tx, agentID, "gw_message_ids", "gw_view_objects", "gw_sessions", "gw_agent_lifecycle", "gw_agent_directory", "gw_agent_projects", "gw_agent_state")
}

func purge(ctx context.Context, tx pgx.Tx, agentID string, tables ...string) error {
	for _, table := range tables {
		if _, err := tx.Exec(ctx, "DELETE FROM "+table+" WHERE agent_id = $1", agentID); err != nil {
			return fmt.Errorf("projection: purge %s: %w", table, err)
		}
	}
	return nil
}

type projector struct {
	tx      pgx.Tx
	agentID string
	created map[string]string

	agent    *Agent
	sessions map[string]*session
	own      []*corev1.Event
	messages map[string]bool
	writes   *pgx.Batch
}

func (p *projector) load(ctx context.Context, events []*corev1.Event) error {
	var ids, messages []string
	for _, e := range events {
		if e.SessionId != nil {
			ids = append(ids, *e.SessionId)
		}
		if id := messageID(e); id != "" {
			messages = append(messages, id)
		}
	}
	p.messages, p.writes = map[string]bool{}, &pgx.Batch{}
	b := &pgx.Batch{}
	b.Queue(selectAgents, []string{p.agentID}).Query(func(rows pgx.Rows) error {
		list, err := pgx.CollectRows(rows, pgx.RowToAddrOfStructByPos[Agent])
		for _, a := range list {
			p.agent = a
		}
		return err
	})
	b.Queue(`SELECT message_id FROM gw_message_ids WHERE agent_id = $1 AND message_id = ANY($2)`, p.agentID, messages).Query(func(rows pgx.Rows) error {
		var id string
		_, err := pgx.ForEachRow(rows, []any{&id}, func() error { p.messages[id] = true; return nil })
		return err
	})
	l := queueSessions(b, ids, math.MaxInt64, events[0].Seq, false)
	if err := p.tx.SendBatch(ctx, b).Close(); err != nil {
		return fmt.Errorf("projection: read what the events change: %w", err)
	}
	p.sessions, p.own = map[string]*session{}, l.own[p.agentID]
	for _, id := range ids {
		if p.sessions[id] != nil {
			continue
		}
		s, err := l.session(ctx, p.tx, id)
		if err != nil {
			return err
		}
		if s != nil {
			p.sessions[id] = s
		}
	}
	return nil
}

func (p *projector) live() error {
	switch {
	case p.agent == nil:
		return refuse("the log has no agent.lifecycle.created yet")
	case p.agent.Deleted:
		return refuse("the agent is deleted")
	}
	return nil
}

func (p *projector) project(ctx context.Context, e *corev1.Event) error {
	if e.Type == "agent.lifecycle.created" {
		if p.agent != nil {
			return refuse("the agent was already created")
		}
	} else if err := p.live(); err != nil {
		return err
	}
	if e.SessionId == nil {
		if strings.HasPrefix(e.Type, "session.") || strings.HasPrefix(e.Type, "message.") {
			return refuse("a %s event needs a session", e.Type)
		}
		if view.AgentLevel(e.Type) {
			p.own = append(p.own, e)
		}
		return p.agentEvent(ctx, e)
	}
	id := *e.SessionId
	s := p.sessions[id]
	switch {
	case e.Type == "session.lifecycle.created":
		if s != nil {
			return refuse("session %s already exists", id)
		}
		if err := p.createSession(ctx, e, e.Data.GetSessionLifecycleCreated()); err != nil {
			return err
		}
		s = newSession(ctx, p.tx, p.agentID, id)
		p.sessions[id] = s
	case s == nil:
		return refuse("session %s does not exist", id)
	case s.src.agent != p.agentID:
		return refuse("session %s belongs to another agent", id)
	case s.Deleted():
		return refuse(ReasonSessionDeleted)
	default:
		s.take(p.own)
		if why := s.Refuse(e); why != "" {
			return refuse("%s", why)
		}
		if err := p.sessionEvent(ctx, e); err != nil {
			return err
		}
	}
	s.Record(e)
	return cmp.Or(s.Err(), p.clock(e))
}

func (p *projector) store(ctx context.Context) error {
	a, b := p.agent, p.writes
	b.Queue(`UPDATE gw_agent_state SET deleted = $2, slept_seq = $3, activity_at = $4, inbox_at = $5, woke_for_inbox_at = $6, lost_event = $7, reboot_event = $8, reboot_reason = $9
WHERE agent_id = $1`, p.agentID, a.Deleted, a.SleptSeq, a.ActivityAt, a.InboxAt, a.WokeForInboxAt, a.LostEvent, a.RebootEvent, a.RebootReason)
	for _, id := range slices.Sorted(maps.Keys(p.sessions)) {
		if err := p.sessions[id].store(b); err != nil {
			return err
		}
	}
	if err := p.tx.SendBatch(ctx, b).Close(); err != nil {
		return fmt.Errorf("projection: write what the events change: %w", err)
	}
	return nil
}

// clock moves the agent's clocks, which never go back.
func (p *projector) clock(e *corev1.Event) error {
	a, d := p.agent, e.Data
	at, err := corejson.ParseTime(e.OccurredAt)
	var last *time.Time
	switch {
	case strings.HasPrefix(e.Type, "agent.inbox."):
		last = &a.InboxAt
	case d.GetAgentSandboxWoke().GetTrigger() == "inbox":
		last = &a.WokeForInboxAt
	case d.GetAgentSandboxRebooted().GetReason() != "cold_boot" && ResetsQuietClock(e.Type):
		last = &a.ActivityAt
	}
	if last != nil && at.After(*last) {
		*last = at
	}
	return err
}

func (p *projector) agentEvent(ctx context.Context, e *corev1.Event) error {
	a, d := p.agent, e.Data
	switch e.Type {
	case "agent.lifecycle.created":
		c := d.GetAgentLifecycleCreated()
		if c.TemplateVersion != nil && *c.TemplateVersion < 1 {
			return refuse("template version %d", *c.TemplateVersion)
		}
		p.agent = &Agent{ID: p.agentID}
		p.writes.Queue(`INSERT INTO gw_agent_lifecycle (agent_id) VALUES ($1) ON CONFLICT DO NOTHING`, p.agentID)
		_, err := p.tx.Exec(ctx, `INSERT INTO gw_agent_state (agent_id, metadata) VALUES ($1, $2)`, p.agentID, corejson.Column{Message: c.GetMetadata()})
		return err
	case "agent.metadata.updated":
		return p.metadata(ctx, "gw_agent_state", "agent_id", p.agentID, d.GetAgentMetadataUpdated().GetChanges())
	case "agent.lifecycle.deleted":
		a.Deleted = true
	case "agent.sandbox.rebooted":
		a.RebootEvent, a.RebootReason = e.Id, d.GetAgentSandboxRebooted().GetReason()
	case "agent.sandbox.slept":
		a.SleptSeq = e.Seq
	case "agent.sandbox.failed":
		if d.GetAgentSandboxFailed().GetReason() == "daemon_hung" {
			a.SleptSeq = e.Seq
			p.writes.Queue(`UPDATE gw_agent_lifecycle SET delivery_paused = true, staged_wake = NULL WHERE agent_id = $1`, p.agentID)
		}
	case "agent.sandbox.lost":
		a.LostEvent = e.Id
	case "agent.sandbox.recreated":
		a.LostEvent = ""
	}
	return p.clock(e)
}

func (p *projector) sessionEvent(ctx context.Context, e *corev1.Event) error {
	d, id := e.Data, *e.SessionId
	set := func(column string, value any) error {
		_, err := p.tx.Exec(ctx, `UPDATE gw_sessions SET `+column+` = $2 WHERE session_id = $1`, id, value)
		return err
	}
	switch e.Type {
	case "message.queued":
		created := p.created[id]
		delete(p.created, id)
		return p.claim(e, created != "" && created == e.GetCause())
	case "session.question.asked":
		return p.timeOut(ctx, e)
	case "session.question.answered":
		return p.claim(e, false)
	case "session.lifecycle.deleted":
		return set("deleted", true)
	case "session.metadata.updated":
		return p.metadata(ctx, "gw_sessions", "session_id", id, d.GetSessionMetadataUpdated().GetChanges())
	case "session.config.updated":
		if _, err := configmerge.Paths(d.GetSessionConfigUpdated().GetTo()); err != nil {
			return refuse("session config: %v", err)
		}
		return set("settings", corejson.Column{Message: d.GetSessionConfigUpdated().GetTo()})
	case "session.config.applied":
		a := d.GetSessionConfigApplied()
		has := &corev1.Config{}
		proto.Merge(has, a.GetConfig())
		if len(a.GetRefused()) > 0 {
			had := &corev1.Config{}
			if err := p.tx.QueryRow(ctx, `SELECT last_applied FROM gw_sessions WHERE session_id = $1`, id).Scan(corejson.Column{Message: had}); err != nil {
				return err
			}
			configmerge.Take(has, had, slices.Collect(maps.Keys(a.GetRefused()))...)
		}
		return set("last_applied", corejson.Column{Message: has})
	}
	return nil
}

func messageID(e *corev1.Event) string {
	d := e.GetData()
	if m := d.GetMessageQueued().GetMessage(); m != nil {
		return m.GetId()
	}
	return d.GetSessionQuestionAnswered().GetMessageId()
}

func (p *projector) claim(e *corev1.Event, created bool) error {
	id := messageID(e)
	if id == "" {
		return nil
	}
	if p.messages[id] {
		return refuse("message id %s is already in the log", id)
	}
	p.messages[id] = true
	p.writes.Queue(`INSERT INTO gw_message_ids (agent_id, message_id, event_id, session_id, seq, session_created) VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT DO NOTHING`, p.agentID, id, e.Id, e.SessionId, e.Seq, created)
	return nil
}

func (p *projector) createSession(ctx context.Context, e *corev1.Event, d *corev1.SessionLifecycleCreatedData) error {
	if d.GetHarness() == "" {
		return refuse("no harness")
	}
	if _, err := configmerge.Paths(d.GetConfig()); err != nil {
		return refuse("config: %v", err)
	}
	p.created[*e.SessionId] = cmp.Or(e.GetCause(), e.Id)
	_, err := p.tx.Exec(ctx, `INSERT INTO gw_sessions (session_id, agent_id, key, cwd, harness, settings, metadata, created_seq, created_at, last_seq, last_activity_at, project_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $8, $10, (SELECT project_id FROM gw_agent_projects WHERE agent_id = $2))`,
		e.SessionId, p.agentID, d.ExternalId, d.Cwd, d.GetHarness(), corejson.Column{Message: configmerge.Merge(&corev1.LayerConfig{}, d.GetConfig())},
		corejson.Column{Message: d.GetMetadata()}, e.Seq, e.OccurredAt, e.RecordedAt)
	var taken *pgconn.PgError
	if errors.As(err, &taken) && taken.ConstraintName == "gw_sessions_key" {
		return refuse("a live session already has external id %q", d.GetExternalId())
	}
	return err
}

func ResetsQuietClock(typ string) bool {
	switch typ {
	case "agent.sandbox.woke", "agent.sandbox.rolled_back", "agent.sandbox.recreated", "agent.sandbox.rebooted",
		"agent.commit.start_failed", "agent.setup.completed", "agent.setup.failed":
		return true
	case "session.lifecycle.created", "session.lifecycle.deleted", "session.config.updated", "session.metadata.updated", "session.question.answered",
		"session.thread.killed", "session.task.killed":
		return false
	}
	return strings.HasPrefix(typ, "message.") || strings.HasPrefix(typ, "session.")
}

// metadata changes keys of an agent's or a session's metadata. A null takes a key away.
func (p *projector) metadata(ctx context.Context, table, key, id string, changes map[string]*corev1.FieldChange) error {
	has := &structpb.Struct{}
	if err := p.tx.QueryRow(ctx, `SELECT metadata FROM `+table+` WHERE `+key+` = $1`, id).Scan(corejson.Column{Message: has}); err != nil {
		return err
	}
	for name, c := range changes {
		if _, null := c.GetTo().GetKind().(*structpb.Value_NullValue); null || c.GetTo().GetKind() == nil {
			delete(has.Fields, name)
			continue
		}
		if has.Fields == nil {
			has.Fields = map[string]*structpb.Value{}
		}
		has.Fields[name] = c.To
	}
	_, err := p.tx.Exec(ctx, `UPDATE `+table+` SET metadata = $2 WHERE `+key+` = $1`, id, corejson.Column{Message: has})
	return err
}
