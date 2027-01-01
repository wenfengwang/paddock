// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"context"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// Work asks the agent's daemon what holds its sandbox, and is nil when no daemon answers.
func (s *Server) Work(ctx context.Context, agentID string, deadline time.Time) (*linkv1.Work, error) {
	r, err := s.request(ctx, agentID, &linkv1.Request{Query: linkv1.Query_QUERY_WORK}, deadline)
	return r.GetResult().GetWork(), err
}

func (s *Server) CheckCommit(ctx context.Context, agentID string, c *linkv1.CheckCommit, deadline time.Time) (*linkv1.Reply, error) {
	return s.request(ctx, agentID, &linkv1.Request{Query: linkv1.Query_QUERY_CHECK_COMMIT, CheckCommit: c}, deadline)
}

func (s *Server) request(ctx context.Context, agentID string, req *linkv1.Request, deadline time.Time) (*linkv1.Reply, error) {
	var cancel context.CancelFunc
	if deadline.IsZero() {
		ctx, cancel = context.WithTimeout(ctx, DefaultRequestDeadline)
	} else {
		ctx, cancel = context.WithDeadline(ctx, deadline)
	}
	defer cancel()
	deadline, _ = ctx.Deadline()
	row, err := readLink(ctx, s.opts.Pool, agentID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil
		}
		return nil, err
	}
	if row == nil || row.DisconnectedSince != nil {
		return nil, nil
	}
	req.Deadline = timestamppb.New(deadline)
	if row.Instance == s.opts.Instance {
		return s.requestLocal(ctx, agentID, req), nil
	}
	client, err := s.client(row.Address)
	if err != nil {
		s.log.Info("link: cannot reach the instance holding a link", "agent_id", agentID, "address", row.Address, "error", err)
		return nil, nil
	}
	resp, err := client.Request(ctx, &linkv1.LinkRequest{AgentId: agentID, Request: req})
	if err != nil {
		s.log.Info("link: a routed request failed", "agent_id", agentID, "address", row.Address, "error", err)
		return nil, nil
	}
	return resp.GetReply(), nil
}

func (s *Server) requestLocal(ctx context.Context, agentID string, req *linkv1.Request) *linkv1.Reply {
	c := s.local(agentID)
	if c == nil {
		return nil
	}
	req = proto.Clone(req).(*linkv1.Request)
	req.RequestId = ids.New("req")
	return c.request(ctx, req)
}

// CanUpdate says that the agent's daemon is linked to this instance and has a release to move to.
func (s *Server) CanUpdate(agentID string) bool {
	c := s.local(agentID)
	return c != nil && c.fetched.Load()
}

// Update tells the agent's daemon to move to the release that it has. While the caller holds the log, the daemon gets
// everything that is appended or acknowledged later after this.
func (s *Server) Update(agentID string) {
	if c := s.local(agentID); c != nil {
		select {
		case c.out <- &linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Update{Update: &linkv1.Update{}}}:
		default:
		}
	}
}

type linkService struct {
	linkv1.UnimplementedLinkServer
	s *Server
}

func (l linkService) Request(ctx context.Context, r *linkv1.LinkRequest) (*linkv1.LinkReply, error) {
	if _, ok := ctx.Deadline(); !ok && r.GetRequest().GetDeadline() != nil {
		d := r.GetRequest().GetDeadline()
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, d.AsTime())
		defer cancel()
	}
	return &linkv1.LinkReply{Reply: l.s.requestLocal(ctx, r.GetAgentId(), r.GetRequest())}, nil
}
