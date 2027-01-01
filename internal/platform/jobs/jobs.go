// SPDX-License-Identifier: AGPL-3.0-only

package jobs

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/wenfengwang/paddock/internal/platform/migrate"
)

type QuestionTimeoutArgs struct {
	AgentID    string    `json:"agentId"`
	SessionID  string    `json:"sessionId"`
	QuestionID string    `json:"questionId"`
	TimeoutAt  time.Time `json:"timeoutAt"`
}

func (QuestionTimeoutArgs) Kind() string { return "question_timeout" }

func (a QuestionTimeoutArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{ScheduledAt: a.TimeoutAt, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

var Queue = func() *river.Client[pgx.Tx] {
	c, err := river.NewClient(riverpgxv5.New(nil), &river.Config{})
	if err != nil {
		panic(err)
	}
	return c
}()

func Migrate(ctx context.Context, db *pgxpool.Pool) error {
	migrator, err := rivermigrate.New(riverpgxv5.New(db), &rivermigrate.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		return fmt.Errorf("river migrator: %w", err)
	}
	return migrate.Locked(ctx, db, func(pgx.Tx) error {
		if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
			return fmt.Errorf("migrate river: %w", err)
		}
		return nil
	})
}
