// SPDX-License-Identifier: AGPL-3.0-only

package usage

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/rows"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

const MaxRows = 10_000

type DeploymentHour struct {
	Project                           string
	Hour                              time.Time
	Model, RequestedMode              string
	ServedSpeed, ReportKind, Outcome  string
	InputTokens, OutputTokens         int64
	CacheReadTokens, CacheWriteTokens int64
	VCPUSeconds, GiBSeconds           float64
}

// DeploymentHours sums the hours that start in [from, to).
func (s *Store) DeploymentHours(ctx context.Context, projects []string, from, to time.Time) ([]DeploymentHour, error) {
	full := func(t time.Time) time.Time { return t.Add(time.Hour - 1).Truncate(time.Hour) }
	found, err := s.DB.Query(ctx, `SELECT project_id, date_trunc('hour', minute, 'UTC'), model, mode, served_speed, report_kind, outcome,
  sum(input_tokens)::bigint, sum(output_tokens)::bigint, sum(cache_read_tokens)::bigint, sum(cache_write_tokens)::bigint,
  sum(vcpu_seconds), sum(gib_seconds)
FROM api_usage WHERE project_id = ANY($1) AND minute >= $2 AND minute < $3 AND scope = 'deployment'
GROUP BY project_id, 2, model, mode, served_speed, report_kind, outcome`, projects, full(from), full(to))
	if err != nil {
		return nil, fmt.Errorf("usage: read deployment hours: %w", err)
	}
	out, err := pgx.CollectRows(found, pgx.RowToStructByPos[DeploymentHour])
	if err != nil {
		return nil, fmt.Errorf("usage: read deployment hours: %w", err)
	}
	for i := range out {
		out[i].Hour = out[i].Hour.UTC()
	}
	return out, nil
}

// Query names whose usage it is about, everybody's of a project when there are no Agents, and how it is cut.
type Query struct {
	Project, Session string
	Agents           []string
	From, To         *time.Time
	Bucket           string
	Group            []string
}

// Read sums the minutes that the period touches. Without a bucket and a group it gives one row, whatever was used.
// Postgres plans each read for its values: one plan for all of them would go through the whole table.
func Read(ctx context.Context, db rows.Querier, q Query) ([]*publicv1.UsageRow, error) {
	found, err := db.Query(ctx, `SELECT date_trunc(NULLIF($6, ''), minute, 'UTC'),
  CASE WHEN 'agent' = ANY($7::text[]) THEN agent_id END,
  CASE WHEN 'session' = ANY($7) THEN NULLIF(session_id, '') END,
  CASE WHEN 'provider' = ANY($7) THEN scope END,
  CASE WHEN 'provider' = ANY($7) THEN provider END,
  CASE WHEN 'model' = ANY($7) THEN NULLIF(model, '') END,
  CASE WHEN 'mode' = ANY($7) THEN NULLIF(mode, '') END,
  sum(input_tokens)::bigint, sum(output_tokens)::bigint, sum(cache_read_tokens)::bigint, sum(cache_write_tokens)::bigint,
  sum(requests)::bigint, sum(errors)::bigint, sum(duration_ms)::bigint, sum(seconds), sum(vcpu_seconds), sum(gib_seconds)
FROM api_usage WHERE ($1 = '' OR project_id = $1) AND ($2::text[] IS NULL OR agent_id = ANY($2)) AND ($3 = '' OR session_id = $3)
  AND minute >= date_trunc('minute', COALESCE($4::timestamptz, '-infinity'), 'UTC') AND minute < COALESCE($5::timestamptz, 'infinity')
GROUP BY 1, 2, 3, 4, 5, 6, 7 ORDER BY 1, 2, 3 NULLS FIRST, 4, 5, 6 NULLS FIRST, 7 NULLS FIRST LIMIT $8`,
		pgx.QueryExecModeCacheDescribe, q.Project, q.Agents, q.Session, q.From, q.To, q.Bucket, q.Group, MaxRows+1)
	if err != nil {
		return nil, fmt.Errorf("usage: read: %w", err)
	}
	out, err := pgx.CollectRows(found, func(row pgx.CollectableRow) (*publicv1.UsageRow, error) {
		var start *time.Time
		r := &publicv1.UsageRow{Usage: &corev1.Usage{}}
		err := row.Scan(&start, &r.Agent, &r.Session, &r.Scope, &r.Provider, &r.Model, &r.Mode,
			&r.Usage.InputTokens, &r.Usage.OutputTokens, &r.Usage.CacheReadTokens, &r.Usage.CacheWriteTokens,
			&r.Requests, &r.Errors, &r.DurationMs, &r.Seconds, &r.VcpuSeconds, &r.GibSeconds)
		if start != nil {
			r.Start = new(corejson.FormatTime(*start))
		}
		return r, err
	})
	switch {
	case err != nil:
		return nil, fmt.Errorf("usage: read: %w", err)
	case len(out) > MaxRows:
		return nil, apierror.Invalid("from", "the answer would hold more than %d entries: ask for a shorter period, a larger bucket or fewer group fields", MaxRows)
	case len(out) == 0 && q.Bucket == "" && len(q.Group) == 0:
		out = append(out, &publicv1.UsageRow{Usage: &corev1.Usage{}})
	}
	return out, nil
}
