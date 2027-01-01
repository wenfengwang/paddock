// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
)

const renewRetry = 30 * time.Second

// renewViews writes anew the state of the sessions that another version of
// the fold wrote. Until then each read folds such a session from its log. It
// is done once a pass finds nothing it can renew: a gateway of the earlier
// version may still have been appending.
func (s *Service) renewViews(ctx context.Context) {
	for s.renewed(ctx) != 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(renewRetry):
		}
	}
}

func (s *Service) renewed(ctx context.Context) (n int) {
	old, err := projection.OldSessions(ctx, s.deps.Pool)
	if err != nil {
		s.log.WarnContext(ctx, "gateway: list the sessions to renew", "error", err.Error())
		return -1
	}
	for _, o := range old {
		if err := o.Renew(ctx, s.deps.Pool, s.store); err != nil {
			s.log.WarnContext(ctx, "gateway: renew a session", "agent_id", o.AgentID, "session_id", o.SessionID,
				"error", err.Error())
			continue
		}
		n++
	}
	return n
}
