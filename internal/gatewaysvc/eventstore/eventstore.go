// SPDX-License-Identifier: AGPL-3.0-only

package eventstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/changes"
)

const (
	DefaultLiveTTL  = 60 * time.Second
	DefaultPoll     = 30 * time.Second
	DefaultPageSize = 500
)

// Store holds one event log per agent, in Postgres.
type Store struct {
	pool, writes *pgxpool.Pool
	changes      *changes.Changes
	opts         Options
	tx           *changes.Tx
}

type Options struct {
	LiveTTL  time.Duration
	PageSize int
	Now      func() time.Time
	Hooks    []Hook
}

// Hook writes what follows from events, in the transaction that appends them.
type Hook func(ctx context.Context, tx *Tx, events []*corev1.Event) error

// New makes a store. Every write to a log takes its connection from writes; reads take theirs from pool, so no number of
// readers can hold back an append.
func New(pool, writes *pgxpool.Pool, changes *changes.Changes, opts Options) *Store {
	if opts.LiveTTL <= 0 {
		opts.LiveTTL = DefaultLiveTTL
	}
	if opts.PageSize <= 0 {
		opts.PageSize = DefaultPageSize
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Store{pool: pool, writes: writes, changes: changes, opts: opts}
}

// In is the store in a transaction of the caller's: a log that is changed there stays held until that one ends.
func (s *Store) In(tx *changes.Tx) *Store {
	in := *s
	in.tx = tx
	return &in
}

// Log is one agent's event log. It comes into being with its first event or epoch. Every method of a deleted log but Delete
// fails with ErrDeleted.
type Log struct {
	s       *Store
	agentID string
}

func (s *Store) Log(agentID string) Log { return Log{s: s, agentID: agentID} }

func logTopic(agentID string) string { return "log/" + agentID }

// AgentTopic is told by whoever changes an agent in a way that no event records.
func AgentTopic(agentID string) string { return "agent/" + agentID }

// Signal tells of every change of the log and of the agent from now on.
func (l Log) Signal(ctx context.Context) <-chan struct{} {
	return l.s.changes.Watch(ctx, logTopic(l.agentID), AgentTopic(l.agentID))
}

// AgentSignal tells only of what no event records.
func (l Log) AgentSignal(ctx context.Context) <-chan struct{} {
	return l.s.changes.Watch(ctx, AgentTopic(l.agentID))
}

type Head struct {
	Offset int64
	Epoch  int64
}

func (l Log) Head(ctx context.Context) (Head, error) {
	var h Head
	var deleted bool
	err := l.s.pool.QueryRow(ctx, `SELECT last_seq, epoch, deleted_at IS NOT NULL FROM gw_agents WHERE agent_id = $1`, l.agentID).Scan(&h.Offset, &h.Epoch, &deleted)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Head{}, nil
	case err != nil:
		return Head{}, fmt.Errorf("eventstore: read log head: %w", err)
	case deleted:
		return Head{}, ErrDeleted
	}
	return h, nil
}

type Filter struct {
	SessionID       *string
	AgentLevelAfter *int64
	Types           []string
}

var (
	ErrFenced       = errors.New("eventstore: fence is not the log's epoch")
	ErrKeyReused    = status.Error(codes.AlreadyExists, "eventstore: event id reused with a different batch")
	ErrDeleted      = error(apierror.NotFound("no such agent"))
	ErrInvalidEvent = errors.New("eventstore: invalid event")
	ErrPending      = error(apierror.Unavailable("forking", "the agent's fork is still copying its log"))
	ErrNotPending   = errors.New("eventstore: the log is not pending a fork's copy")
	ErrStopMissing  = errors.New("eventstore: the fork's snapshot holds no stop event")
)

type InvalidEventError struct {
	Index  int
	ID     string
	Reason string
}

func (e *InvalidEventError) Error() string {
	if e.Index < 0 {
		return fmt.Sprintf("eventstore: invalid event: %s", e.Reason)
	}
	return fmt.Sprintf("eventstore: invalid event %d (%q): %s", e.Index, e.ID, e.Reason)
}

func (e *InvalidEventError) Is(target error) bool { return target == ErrInvalidEvent }

func (e *InvalidEventError) GRPCStatus() *status.Status {
	return status.New(codes.FailedPrecondition, e.Error())
}
