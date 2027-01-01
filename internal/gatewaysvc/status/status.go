// SPDX-License-Identifier: AGPL-3.0-only

package status

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const (
	Sleeping = "sleeping"
	Awake    = "awake"
	Lost     = "lost"
)

type Link interface {
	Work(ctx context.Context, agentID string, deadline time.Time) (*linkv1.Work, error)
}

type Options struct {
	Runtime svcv1.RuntimeClient
	Link    Link
	Log     *slog.Logger
}

type Service struct {
	opts Options
}

const deadline = 5 * time.Second

func New(opts Options) *Service {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	return &Service{opts: opts}
}

func (s *Service) SandboxStates(ctx context.Context, agentIDs []string) (map[string]string, error) {
	resp, err := s.opts.Runtime.GetSandboxStates(ctx, &svcv1.GetSandboxStatesRequest{AgentIds: agentIDs})
	if err != nil {
		return nil, fmt.Errorf("status: read the sandbox states: %w", err)
	}
	out := make(map[string]string, len(agentIDs))
	for _, id := range agentIDs {
		st, ok := resp.GetStates()[id]
		switch {
		case !ok:
			st = Sleeping
		case st != Sleeping && st != Awake && st != Lost:
			return nil, fmt.Errorf("status: the runtime says sandbox state %q for %s", st, id)
		}
		out[id] = st
	}
	return out, nil
}

func (s *Service) Holds(ctx context.Context, agentID string) *corev1.StringList {
	work, err := s.opts.Link.Work(ctx, agentID, time.Now().Add(deadline))
	if err != nil {
		s.opts.Log.Warn("status: ask the daemon", "agent_id", agentID, "error", err)
		return nil
	}
	return work.GetHolds()
}
