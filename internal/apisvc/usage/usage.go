// SPDX-License-Identifier: AGPL-3.0-only

package usage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/rows"
)

const (
	Retention     = 72 * time.Hour
	SessionHeader = "Paddock-Session"
	CallIDPrefix  = "mcall"

	ScopeDeployment = "deployment"
	ScopeProject    = "project"

	ReportFinal   = "final"
	ReportPartial = "partial"
	ReportMissing = "missing"
)

type Tokens struct {
	Input      int64 `json:"inputTokens"`
	Output     int64 `json:"outputTokens"`
	CacheRead  int64 `json:"cacheReadTokens"`
	CacheWrite int64 `json:"cacheWriteTokens"`
}

type ModelCall struct {
	ID          string    `json:"-"`
	At          time.Time `json:"-"`
	Project     string    `json:"-"`
	Agent       string    `json:"agent"`
	Session     string    `json:"session,omitempty"`
	Provider    string    `json:"provider"`
	Scope       string    `json:"scope"`
	Model       string    `json:"model"`
	Mode        string    `json:"mode,omitempty"`
	ServedSpeed string    `json:"servedSpeed,omitempty"`
	ReportKind  string    `json:"reportKind"`
	Usage       Tokens    `json:"usage"`
	DurationMs  int64     `json:"durationMs"`
	OK          bool      `json:"ok"`
}

type SandboxRun struct {
	Project   string    `json:"-"`
	Agent     string    `json:"agent"`
	Provider  string    `json:"provider"`
	Scope     string    `json:"scope"`
	StartedAt time.Time `json:"startedAt"`
	EndedAt   time.Time `json:"endedAt"`
	VCPUs     float64   `json:"vcpus,omitempty"`
	MemoryGiB float64   `json:"memoryGiB,omitempty"`
}

// minute is what one agent used in a minute in one way: a row of api_usage, whose key ends with the outcome.
type minute struct {
	ProjectID        string
	Minute           time.Time
	AgentID          string
	SessionID        string
	Scope, Provider  string
	Model, Mode      string
	ServedSpeed      string
	ReportKind       string
	Outcome          string
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	Requests, Errors int64
	DurationMs       int64
	Seconds          float64
	VcpuSeconds      float64
	GibSeconds       float64
}

var minutes = rows.Table[minute]{Name: "api_usage", Key: 11, Sums: true}

type Store struct {
	DB  *pgxpool.Pool
	Now func() time.Time
}

func ValidScope(scope string) bool { return scope == ScopeDeployment || scope == ScopeProject }

func (s *Store) RecordModelCall(ctx context.Context, c ModelCall) error {
	if c.ID == "" || c.Project == "" || c.Agent == "" || c.Provider == "" || c.Model == "" {
		return errors.New("usage: a model call needs its id, project, agent, provider and model")
	}
	if !ValidScope(c.Scope) {
		return fmt.Errorf("usage: a model call's scope is deployment or project, not %q", c.Scope)
	}
	if c.ReportKind == "" {
		return errors.New("usage: a model call needs its report kind")
	}
	used := minute{ProjectID: c.Project, Minute: c.At.Truncate(time.Minute), AgentID: c.Agent, SessionID: c.Session, Scope: c.Scope, Provider: c.Provider,
		Model: c.Model, Mode: c.Mode, ServedSpeed: c.ServedSpeed, ReportKind: c.ReportKind, Outcome: "success",
		InputTokens: c.Usage.Input, OutputTokens: c.Usage.Output, CacheReadTokens: c.Usage.CacheRead, CacheWriteTokens: c.Usage.CacheWrite,
		Requests: 1, DurationMs: c.DurationMs}
	if !c.OK {
		used.Outcome, used.Errors = "failure", 1
	}
	return s.record(ctx, c.ID, c.At, c.Project, c, &used)
}

// RecordSandboxRun takes a run by its agent and start, to the millisecond, and cuts it at every full minute.
func (s *Store) RecordSandboxRun(ctx context.Context, r SandboxRun) error {
	if r.Project == "" || r.Agent == "" || r.Provider == "" {
		return errors.New("usage: a sandbox run needs its project, agent and provider")
	}
	if !ValidScope(r.Scope) {
		return fmt.Errorf("usage: a sandbox run's scope is deployment or project, not %q", r.Scope)
	}
	if r.EndedAt.Before(r.StartedAt) {
		return errors.New("usage: a sandbox run ends before it starts")
	}
	var used []*minute
	for from := r.StartedAt; from.Before(r.EndedAt); {
		start, to := from.Truncate(time.Minute), r.EndedAt
		if next := start.Add(time.Minute); next.Before(to) {
			to = next
		}
		ran := to.Sub(from).Seconds()
		used = append(used, &minute{ProjectID: r.Project, Minute: start, AgentID: r.Agent, Scope: r.Scope, Provider: r.Provider,
			Seconds: ran, VcpuSeconds: ran * r.VCPUs, GibSeconds: ran * r.MemoryGiB})
		from = to
	}
	return s.record(ctx, r.Agent+"@"+corejson.FormatTime(r.StartedAt.Round(time.Millisecond)), r.EndedAt, r.Project, r, used...)
}

// record keeps a raw record and adds what it used to the minutes, both or neither. One that is there already adds nothing,
// nor does one of a project that is gone, or one so late that it may have been there and swept.
func (s *Store) record(ctx context.Context, id string, at time.Time, project string, doc any, used ...*minute) error {
	if at.Before(s.Now().Add(-Retention)) {
		return nil
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO api_usage_records (id, at, project_id, doc)
SELECT $1::text, $2::timestamptz, id, $4::jsonb FROM api_projects WHERE id = $3 FOR SHARE ON CONFLICT DO NOTHING`, id, at, project, doc)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		batch := &pgx.Batch{}
		minutes.Write(batch, used...)
		return tx.SendBatch(ctx, batch).Close()
	})
	if err != nil {
		return fmt.Errorf("usage: record %s: %w", id, err)
	}
	return nil
}

func (s *Store) Sweep(ctx context.Context) error {
	if _, err := s.DB.Exec(ctx, `DELETE FROM api_usage_records WHERE at < $1`, s.Now().Add(-Retention)); err != nil {
		return fmt.Errorf("usage: sweep raw records: %w", err)
	}
	return nil
}

func Retry(ctx context.Context, log *slog.Logger, what string, write func(context.Context) error) {
	delay := time.Second
	for attempt := 1; ; attempt++ {
		err := write(ctx)
		if err == nil {
			return
		}
		if attempt == 5 || ctx.Err() != nil {
			log.ErrorContext(ctx, "usage not recorded", "record", what, "attempts", attempt, "error", err)
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		delay *= 2
	}
}
