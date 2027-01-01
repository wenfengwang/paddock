// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"errors"
	"fmt"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

var daemonTypes = map[string]bool{
	"agent.sandbox.rebooted":        true,
	"agent.commit.start_failed":     true,
	"agent.setup.completed":         true,
	"agent.setup.failed":            true,
	"session.thread.started":        true,
	"session.thread.ended":          true,
	"session.thread.killed":         true,
	"session.turn.started":          true,
	"session.turn.ended":            true,
	"session.task.started":          true,
	"session.task.ended":            true,
	"session.task.killed":           true,
	"session.context.compacted":     true,
	"session.error.raised":          true,
	"session.run.ended":             true,
	"session.model_message.stopped": true,
	"session.harness.changed":       true,
	"session.harness.emitted":       true,
	"session.config.applied":        true,
	"message.queued":                true,
	"message.accepted":              true,
	"message.cancelled":             true,
	"message.created":               true,
	"session.question.asked":        true,
}

type rejection struct{ reason string }

func (r *rejection) Error() string { return r.reason }

func reject(format string, args ...any) error {
	return &rejection{reason: fmt.Sprintf(format, args...)}
}

func (c *conn) daemonEvent(i int, e *linkv1.Event) (*corev1.Event, error) {
	bad := func(format string, args ...any) (*corev1.Event, error) {
		return nil, reject("event %d (%s %s): %s", i, e.GetType(), e.GetId(), fmt.Sprintf(format, args...))
	}
	if !daemonTypes[e.GetType()] {
		return bad("a daemon may not write this type")
	}
	if typ := corejson.EventType(e.GetData()); typ != e.GetType() {
		return bad("the type does not match its data (%s)", typ)
	}
	switch {
	case e.GetId() == "":
		return bad("no id")
	case e.GetOccurredAt() == "":
		return bad("no time")
	case e.GetActor().GetKind() == "":
		return bad("no actor")
	}
	if strings.HasPrefix(e.GetType(), "agent.") {
		if e.SessionId != nil || e.ThreadId != nil || e.TurnId != nil {
			return bad("it is an agent-level event")
		}
		if r := e.GetData().GetAgentSandboxRebooted(); r != nil && r.GetReason() != "cold_boot" {
			return bad("a daemon records only a cold_boot reboot, not %q", r.GetReason())
		}
	} else if e.GetSessionId() == "" {
		return bad("no session")
	}
	if e.GetType() == "message.queued" {
		if k := e.GetData().GetMessageQueued().GetMessage().GetKind(); k != "system" {
			return bad("a daemon queues only system messages, not %q", k)
		}
	}
	return &corev1.Event{Id: e.GetId(), Type: e.GetType(), SessionId: e.SessionId, ThreadId: e.ThreadId, TurnId: e.TurnId,
		Actor: e.GetActor(), Cause: e.Cause, OccurredAt: e.GetOccurredAt(), Data: e.GetData()}, nil
}

func (c *conn) apply(events ...*corev1.Event) (rejected error, ok bool) {
	ctx := c.ctx
	err := c.s.opts.Store.Log(c.agentID).Change(ctx, func(tx *eventstore.Tx) error {
		if tx.Epoch != c.epoch {
			return eventstore.ErrFenced
		}
		if known, err := tx.Repeated(ctx, events...); err != nil || known {
			return err
		}
		if err := held(ctx, tx, c.agentID); err != nil {
			return err
		}
		if err := tx.Append(ctx, events...); err != nil {
			return err
		}
		for _, e := range events {
			if e.Type == "agent.sandbox.rebooted" {
				if err := projection.BindReboot(ctx, tx, c.agentID, e.Id, c.instanceID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	why := refusal(err)
	switch {
	case err == nil:
		return nil, true
	case why != "":
		if why != projection.ReasonSessionDeleted {
			c.s.log.Warn("link: the log refused a stored frame", "agent_id", c.agentID, "error", err)
		}
		return &rejection{reason: why}, true
	case errors.Is(err, eventstore.ErrFenced):
		c.close(errFenced)
	case errors.Is(err, errHeld):
		c.close(errHeld)
	case errors.Is(err, eventstore.ErrDeleted):
		c.close(status.Error(codes.NotFound, "link: the agent's log is deleted"))
	case ctx.Err() != nil:
	default:
		c.s.log.Warn("link: append failed; closing the link so the daemon resends", "agent_id", c.agentID, "error", err)
		c.close(status.Error(codes.Unavailable, "link: append failed"))
	}
	return nil, false
}

// refusal is why the log will never take what a daemon sent. It is empty for any other error.
func refusal(err error) string {
	var refused *projection.RefusedError
	var invalid *eventstore.InvalidEventError
	switch {
	case errors.As(err, &refused):
		return refused.Reason
	case errors.As(err, &invalid), errors.Is(err, eventstore.ErrKeyReused):
		return status.Convert(err).Message()
	}
	return ""
}

func (c *conn) ack(frame uint64, rej error) {
	a := &linkv1.Ack{UpToFrame: frame}
	if rej != nil {
		c.s.log.Warn("link: rejected a stored frame", "agent_id", c.agentID, "frame", frame, "reason", rej.Error())
		a.Rejected = []*linkv1.Rejected{{Frame: frame, Reason: rej.Error()}}
	}
	c.send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Ack{Ack: a}})
}

func (c *conn) appendFrame(f *linkv1.Append) {
	if len(f.GetEvents()) == 0 {
		c.ack(f.GetFrame(), reject("an Append without events"))
		return
	}
	events := make([]*corev1.Event, len(f.GetEvents()))
	for i, e := range f.GetEvents() {
		ev, err := c.daemonEvent(i, e)
		if err != nil {
			c.ack(f.GetFrame(), err)
			return
		}
		events[i] = ev
	}
	if rej, ok := c.apply(events...); ok {
		c.ack(f.GetFrame(), rej)
	}
}

func (c *conn) partial(p *linkv1.Partial) {
	c.publish(p.GetData().GetMessageId(), &corev1.Event{SessionId: &p.SessionId, ThreadId: &p.ThreadId, TurnId: &p.TurnId, OccurredAt: p.GetOccurredAt(),
		Data: &corev1.EventData{Data: &corev1.EventData_MessagePartial{MessagePartial: p.GetData()}}})
}

func (c *conn) progress(p *linkv1.Progress) {
	c.publish(p.GetData().GetCallId(), &corev1.Event{SessionId: &p.SessionId, ThreadId: &p.ThreadId, TurnId: &p.TurnId, OccurredAt: p.GetOccurredAt(),
		Data: &corev1.EventData{Data: &corev1.EventData_MessageProgress{MessageProgress: p.GetData()}}})
}

func (c *conn) publish(key string, e *corev1.Event) {
	drop := func(reason string) {
		c.s.log.Info("link: dropped a live frame", "agent_id", c.agentID, "type", corejson.EventType(e.Data), "reason", reason)
	}
	if key == "" || e.GetSessionId() == "" || e.GetThreadId() == "" || e.GetTurnId() == "" {
		drop("it needs a key, a session, a thread and a turn")
		return
	}
	e.Actor = &corev1.Actor{Kind: "agent"}
	err := c.s.opts.Store.Log(c.agentID).Publish(c.ctx, c.epoch, eventstore.LiveFrame{Key: key, Event: e})
	switch {
	case err == nil, c.ctx.Err() != nil:
	case errors.Is(err, eventstore.ErrFenced):
		c.close(errFenced)
	default:
		drop(err.Error())
	}
}

func (c *conn) liveReport(r *linkv1.LiveReport) {
	drop := func(reason string) {
		c.s.log.Info("link: dropped a live report", "agent_id", c.agentID, "session_id", r.GetSessionId(), "reason", reason)
	}
	if r.GetSessionId() == "" || r.GetFacts() == nil && r.GetWork() == nil {
		drop("it needs a session, and facts or work")
		return
	}
	if _, err := livefacts.Report(c.ctx, c.s.opts.Pool, c.agentID, c.epoch, r); err != nil && c.ctx.Err() == nil {
		drop(err.Error())
	}
}

func (c *conn) harnessReport(r *linkv1.HarnessReport) {
	drop := func(reason string) {
		c.s.log.Info("link: dropped a harness report", "agent_id", c.agentID, "harness", r.GetHarness(), "reason", reason)
	}
	if r.GetHarness() == "" || r.GetCommands() == nil {
		drop("it needs a harness and commands")
		return
	}
	at, err := corejson.ParseTime(r.GetCheckedAt())
	if err != nil {
		drop(err.Error())
		return
	}
	facts := &publicv1.AgentHarness{Commands: r.GetCommands(), Subagents: r.GetSubagents()}
	if err := livefacts.ReportHarness(c.ctx, c.s.opts.Pool, c.agentID, c.epoch, r.GetHarness(), facts, at); err != nil && c.ctx.Err() == nil {
		drop(err.Error())
	}
}
