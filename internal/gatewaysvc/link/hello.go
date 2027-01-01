// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type linkRow struct {
	Instance          string
	Address           string
	InstanceID        string
	LastHeard         time.Time
	DisconnectedSince *time.Time
}

func readLink(ctx context.Context, q projection.Querier, agentID string) (*linkRow, error) {
	var r linkRow
	err := q.QueryRow(ctx, `SELECT gateway_instance, address, instance_id, last_heard, disconnected_since FROM gw_links WHERE agent_id = $1`, agentID).
		Scan(&r.Instance, &r.Address, &r.InstanceID, &r.LastHeard, &r.DisconnectedSince)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("link: read gw_links: %w", err)
	}
	return &r, nil
}

// hello gives the agent its next epoch and what the daemon has to know. Whatever changes after that is for the follower.
func (s *Server) hello(ctx context.Context, h *linkv1.Hello) (*conn, error) {
	c := &conn{s: s, agentID: h.GetAgentId(), instanceID: h.GetInstanceId(),
		out: make(chan *linkv1.GatewayFrame, sendQueue), pending: map[string]chan *linkv1.Reply{}}
	if _, _, err := admit(ctx, s.opts.Pool, h); err != nil {
		return nil, err
	}
	sandbox, err := s.opts.Sandbox(ctx, c.agentID)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "link: the agent's sandbox: %v", err)
	}
	c.endpoints, c.baseURL = sandbox.ModelEndpoints, sandbox.ModelBaseURL
	if err := s.opts.Store.Log(c.agentID).Change(ctx, func(tx *eventstore.Tx) error {
		a, previous, err := admit(ctx, tx, h)
		if err != nil {
			return err
		}
		if previous != nil {
			c.heardBefore = previous.LastHeard
		}
		if err := tx.Raise(ctx); err != nil {
			return err
		}
		staged, err := a.Staged()
		if err != nil {
			return err
		}
		reconnect := previous.of(h)
		var events []*corev1.Event
		if staged != nil {
			events = append(events, staged)
		}
		if !reconnect && h.GetStart() == linkv1.Start_START_UPDATE {
			events = append(events, &corev1.Event{Data: &corev1.EventData{Data: &corev1.EventData_AgentDaemonUpgraded{
				AgentDaemonUpgraded: &corev1.AgentDaemonUpgradedData{From: h.GetPreviousVersion(), To: h.GetDaemonVersion()}}}})
		}
		if err := tx.Append(ctx, events...); err != nil {
			return err
		}
		if start := h.GetStart(); !reconnect && (start == linkv1.Start_START_CRASH || start == linkv1.Start_START_RESTART) {
			left, err := projection.Left(ctx, tx, c.agentID)
			if err == nil {
				err = tx.Append(ctx, left...)
			}
			if err != nil {
				return err
			}
		}
		c.epoch, c.head, c.lastHeard = tx.Epoch, tx.Head, s.now()
		c.written = c.lastHeard
		if _, err := tx.Exec(ctx, `INSERT INTO gw_links (agent_id, gateway_instance, address, epoch, instance_id, last_heard, disconnected_since)
VALUES ($1, $2, $3, $4, $5, $6, NULL)
ON CONFLICT (agent_id) DO UPDATE SET gateway_instance = excluded.gateway_instance, address = excluded.address, epoch = excluded.epoch,
  instance_id = excluded.instance_id, last_heard = excluded.last_heard, disconnected_since = NULL`,
			c.agentID, s.opts.Instance, s.opts.Address, c.epoch, c.instanceID, c.lastHeard); err != nil {
			return fmt.Errorf("link: record link: %w", err)
		}
		if err := a.Hello(ctx, tx, staged, c.instanceID, !reconnect && h.GetStart() == linkv1.Start_START_REBOOT); err != nil {
			return err
		}
		fresh := staged.GetType() == "agent.sandbox.rolled_back" || (!reconnect && h.GetStart() == linkv1.Start_START_FIRST_BOOT)
		if err := s.opts.Inbox.Connected(ctx, tx, c.agentID, h.GetInboxRuns(), fresh); err != nil {
			return err
		}
		if c.welcome, c.sessions, err = projection.Welcome(ctx, tx, a, c.instanceID); err != nil {
			return err
		}
		c.live, err = s.opts.Directory.Live(ctx, tx, c.agentID)
		return err
	}); err != nil {
		return nil, err
	}
	w := c.welcome
	w.ProtocolVersion, w.Epoch, w.DaemonRelease = ProtocolVersion, uint64(c.epoch), s.opts.DaemonRelease
	w.AgentLive, w.ModelEndpoints, w.SandboxResumes, w.RunLimits = c.live, c.endpoints, sandbox.Resumes, s.opts.Inbox.RunLimits()
	return c, nil
}

// admit reads the agent and its last link, and refuses a daemon that cannot have a new one.
func admit(ctx context.Context, q projection.Querier, h *linkv1.Hello) (*projection.Agent, *linkRow, error) {
	a, err := projection.ReadAgent(ctx, q, h.GetAgentId())
	switch {
	case err != nil:
		return nil, nil, err
	case !a.Live():
		return nil, nil, projection.ErrNotFound
	case a.ForkingOp != "":
		return nil, nil, errHeld
	case a.LostEvent != "":
		return nil, nil, errLost
	}
	previous, err := readLink(ctx, q, a.ID)
	if err == nil && !previous.of(h) && !knownStart(h.GetStart()) {
		err = status.Errorf(codes.InvalidArgument, "link: a new daemon instance needs a start reason, got %v", h.GetStart())
	}
	return a, previous, err
}

// of says whether the link was the same daemon instance's.
func (r *linkRow) of(h *linkv1.Hello) bool { return r != nil && r.InstanceID == h.GetInstanceId() }

func knownStart(start linkv1.Start) bool {
	switch start {
	case linkv1.Start_START_FIRST_BOOT, linkv1.Start_START_REBOOT, linkv1.Start_START_CRASH, linkv1.Start_START_RESTART, linkv1.Start_START_UPDATE:
		return true
	}
	return false
}

var (
	errHeld = status.Error(codes.FailedPrecondition, "link: a fork holds the agent")
	errLost = status.Error(codes.FailedPrecondition, "link: the agent's sandbox is lost")
)

func held(ctx context.Context, q projection.Querier, agentID string) error {
	if a, err := projection.ReadAgent(ctx, q, agentID); err != nil || a != nil && a.ForkingOp != "" {
		return cmp.Or(err, errHeld)
	}
	return nil
}
