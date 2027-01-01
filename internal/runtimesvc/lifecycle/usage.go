// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// count writes down how long a sandbox ran: when it stops, and every ten minutes while it runs on.
func (s store) count(ctx context.Context, tx pgx.Tx, before Record, r *Record) error {
	now, ran, runs := s.now(), before.Run, r.counted()
	cut := !ran.Since.IsZero() && (!runs || now.Sub(ran.Since) >= keepEvery)
	switch {
	case !runs:
		r.Run.Since = time.Time{}
	case cut, ran.Since.IsZero():
		r.Run.Since = now
	}
	if !cut || !now.After(ran.Since) {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO runtime_usage_runs
(agent_id, started_at, ended_at, provider, scope, vcpus, memory_gib)
VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`,
		r.AgentID, ran.Since, now, before.Provider, scope(before.Provider), ran.VCPUs, ran.MemoryGiB)
	return err
}

func (s store) runs(ctx context.Context) ([]*svcv1.RecordSandboxRunRequest, error) {
	rows, err := s.pool.Query(ctx, `SELECT agent_id, provider, scope, started_at, ended_at, vcpus, memory_gib
FROM runtime_usage_runs ORDER BY started_at LIMIT 500`)
	if err != nil {
		return nil, fmt.Errorf("lifecycle: read the sandbox runs: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*svcv1.RecordSandboxRunRequest, error) {
		var from, to time.Time
		r := &svcv1.RecordSandboxRunRequest{}
		err := row.Scan(&r.AgentId, &r.Provider, &r.Scope, &from, &to, &r.Vcpus, &r.MemoryGib)
		r.StartedAt, r.EndedAt = timestamppb.New(from), timestamppb.New(to)
		return r, err
	})
}

// handRuns gives the runs to the api. One that it did not take is given to it again.
func (s *Service) handRuns(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	runs, err := s.store.runs(ctx)
	for _, r := range runs {
		_, err = s.opts.Api.RecordSandboxRun(ctx, r)
		if c := status.Code(err); c == codes.NotFound || c == codes.InvalidArgument {
			s.log.Warn("lifecycle: the api refused a sandbox run; dropping it", "agent_id", r.GetAgentId(), "error", err)
			err = nil
		}
		if err == nil {
			_, err = s.store.pool.Exec(ctx, `DELETE FROM runtime_usage_runs WHERE agent_id = $1 AND started_at = $2`,
				r.GetAgentId(), r.GetStartedAt().AsTime())
		}
		if err != nil {
			break
		}
	}
	if err != nil {
		s.log.Warn("lifecycle: hand the sandbox runs to the api; keeping what it did not take", "error", err)
	}
}
