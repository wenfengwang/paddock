// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"cmp"
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

var followTypes = []string{
	"message.queued",
	"session.lifecycle.created",
	"session.lifecycle.deleted",
	"session.config.updated",
	"agent.commit.accepted",
	"agent.template.available",
	"session.question.answered",
}

// follow gives the daemon what others do with the agent: the events of the log, and at a signal of the
// agent and at each beat what no event tells. It ends when a newer link has the agent.
func (c *conn) follow() error {
	log := c.s.opts.Store.Log(c.agentID)
	events, agent := log.Signal(c.ctx), log.AgentSignal(c.ctx)
	f := log.Follow(c.head, eventstore.Filter{Types: followTypes})
	beat := time.NewTicker(c.s.opts.HeartbeatInterval)
	defer beat.Stop()
	for {
		if err := c.look(f); err != nil {
			return err
		}
		select {
		case <-c.ctx.Done():
			return nil
		case <-events:
			continue
		case <-agent:
		case <-beat.C:
			c.refreshEndpoints()
		}
		if err := c.sendLive(nil); err != nil {
			return err
		}
	}
}

// look forwards what is new in the log, unless the agent goes to sleep: the next Welcome has it then.
func (c *conn) look(f *eventstore.Follower) error {
	for more := true; more; {
		var items []eventstore.Item
		var err error
		if items, more, err = f.Look(c.ctx); err != nil {
			return err
		}
		if f.Epoch != c.epoch {
			return eventstore.ErrFenced
		}
		for _, item := range items {
			if item.Event == nil {
				continue
			}
			a, err := projection.ReadAgent(c.ctx, c.s.opts.Pool, c.agentID)
			if err != nil || a == nil {
				return cmp.Or(err, projection.ErrNotFound)
			}
			if a.Paused {
				continue
			}
			if err := c.forward(item.Event); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *conn) forward(e *corev1.Event) error {
	only := e.Seq
	switch e.Type {
	case "agent.commit.accepted":
		return c.sendLive(e)
	case "agent.template.available":
		return c.sendLive(nil)
	case "session.lifecycle.deleted":
		c.send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_SessionDeleted{SessionDeleted: &linkv1.SessionDeleted{SessionId: e.GetSessionId(), EventId: e.Id}}})
		return nil
	case "session.lifecycle.created":
		only = 0
	}
	st, err := projection.SessionState(c.ctx, c.s.opts.Pool, e.GetSessionId(), only)
	if err != nil {
		return err
	}
	changed := &linkv1.SessionChanged{Session: st}
	if e.Type == "session.config.updated" {
		if later, err := c.superseded(e, eventstore.Filter{SessionID: e.SessionId, Types: []string{e.Type}}); err != nil || later {
			return err
		}
		changed.ConfigCause = &e.Id
	}
	if len(st.Queued) > 0 {
		c.refreshEndpoints()
		if err := c.sendLive(nil); err != nil {
			return err
		}
	}
	c.send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_SessionChanged{SessionChanged: changed}})
	return nil
}

func (c *conn) usage() {
	t := time.NewTicker(c.s.opts.UsageInterval)
	defer t.Stop()
	var sent *linkv1.AgentUsage
	for {
		used, err := c.s.opts.Usage(c.ctx, c.agentID)
		switch {
		case c.ctx.Err() != nil:
			return
		case err != nil:
			c.s.log.Warn("link: read what the agent used", "agent_id", c.agentID, "error", err)
		case !proto.Equal(used, sent):
			c.send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_AgentUsage{AgentUsage: used}})
			sent = used
		}
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (c *conn) sendLive(e *corev1.Event) error {
	var live *linkv1.AgentLive
	oneMoment := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly} // no pack of a version after the live one
	if err := pgx.BeginTxFunc(c.ctx, c.s.opts.Pool, oneMoment, func(tx pgx.Tx) (err error) {
		live, err = c.s.opts.Directory.Live(c.ctx, tx, c.agentID)
		return err
	}); err != nil {
		return err
	}
	// A new live version comes with its event as cause, and only then.
	if e == nil && live.GetLive().GetCommit() != c.live.GetLive().GetCommit() || sameLive(live, c.live) {
		return nil
	}
	last := proto.CloneOf(live)
	if e != nil {
		if later, err := c.superseded(e, eventstore.Filter{Types: []string{e.Type}}); err != nil || later {
			return err
		}
		live.Cause = &e.Id
	}
	c.live = last
	c.send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_AgentLive{AgentLive: live}})
	return nil
}

func sameLive(a, b *linkv1.AgentLive) bool {
	a, b = proto.CloneOf(a), proto.CloneOf(b)
	for _, l := range []*linkv1.AgentLive{a, b} {
		if v := l.GetLive(); v != nil {
			v.Inbox = nil
		}
	}
	return proto.Equal(a, b)
}

func (c *conn) refreshEndpoints() {
	ctx, cancel := context.WithTimeout(c.ctx, DefaultRequestDeadline)
	defer cancel()
	eps, err := c.s.opts.ModelEndpoints(ctx, c.agentID)
	if err != nil {
		if c.ctx.Err() == nil {
			c.s.log.Warn("link: read the model endpoints", "agent_id", c.agentID, "error", err)
		}
		return
	}
	for _, e := range eps {
		e.BaseUrl = c.baseURL
	}
	if sameEndpoints(eps, c.endpoints) {
		return
	}
	c.endpoints = eps
	c.send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_ModelEndpoints{ModelEndpoints: &linkv1.ModelEndpoints{Endpoints: eps}}})
}

func sameEndpoints(a, b map[string]*linkv1.ModelEndpoint) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !proto.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

// superseded says whether a later event has changed the same again: its frame has the values after both.
func (c *conn) superseded(e *corev1.Event, f eventstore.Filter) (bool, error) {
	later, _, err := c.s.opts.Store.Log(c.agentID).Read(c.ctx, eventstore.ReadOptions{After: e.Seq, Limit: 1, Filter: f})
	if err != nil {
		return false, err
	}
	return len(later) > 0, nil
}
