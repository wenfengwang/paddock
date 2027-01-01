// SPDX-License-Identifier: AGPL-3.0-only

package viewstore

import (
	"cmp"
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

type Session struct {
	AgentID    string
	ID         string
	CreatedSeq int64
}

func (s Session) Filter() eventstore.Filter {
	after := s.CreatedSeq
	return eventstore.Filter{SessionID: &s.ID, AgentLevelAfter: &after}
}

type Options struct {
	Now func() time.Time
	Log *slog.Logger
}

type Store struct {
	log    *eventstore.Store
	db     *pgxpool.Pool
	now    func() time.Time
	logger *slog.Logger
	slots  chan struct{}
}

func New(log *eventstore.Store, db *pgxpool.Pool, opts Options) *Store {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	slots := int32(1)
	if db != nil {
		conns := db.Config().MaxConns
		slots = max(1, conns-max(2, conns/4))
	}
	return &Store{log: log, db: db, now: opts.Now, logger: cmp.Or(opts.Log, slog.Default()), slots: make(chan struct{}, slots)}
}

func (s *Store) ViewSlots() int { return cap(s.slots) }

// tx runs fn in a transaction on one of the slots the store's transactions
// share, which leave a quarter of the pool, and at least 2 connections, to
// the rest of the gateway: however many sessions are read at once, a send,
// an append's reads or a job never queue behind them. fn must not start
// another of the store's transactions.
func (s *Store) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.slots }()
	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, fn)
}

func (s *Store) liveFrames(ctx context.Context, q eventstore.Querier, sess Session, f *view.Fold) ([]view.Change, error) {
	frames, err := s.log.Log(sess.AgentID).Latest(ctx, q, sess.ID)
	if err != nil {
		return nil, err
	}
	var out []view.Change
	for _, fr := range frames {
		out = append(out, f.Apply(fr.Event)...)
	}
	return out, f.Err()
}

func (s *Store) Summaries(ctx context.Context, q projection.Querier, sessions []Session) (map[string]*publicv1.SessionSummary, error) {
	ids := make([]string, len(sessions))
	for i, sess := range sessions {
		ids[i] = sess.ID
	}
	var folds map[string]*view.Fold
	read := func(tx pgx.Tx) (err error) {
		folds, err = projection.ListViews(ctx, tx, ids, s.now())
		if folds != nil && err != nil {
			s.logger.WarnContext(ctx, "viewstore: a listed session cannot be read", "error", err.Error())
			return nil
		}
		return err
	}
	var err error
	if tx, ok := q.(pgx.Tx); ok {
		err = read(tx)
	} else {
		err = s.tx(ctx, read)
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]*publicv1.SessionSummary, len(folds))
	for id, f := range folds {
		out[id] = f.Summary()
	}
	return out, nil
}

const latest = math.MaxInt64

// View reads a session, with what streams right now if live asks for it.
func (s *Store) View(ctx context.Context, sess Session, live bool, fn func(f *view.Fold) error) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		f, err := projection.LoadView(ctx, tx, sess.ID, latest, s.now())
		if err != nil {
			return err
		}
		if live {
			if _, err := s.liveFrames(ctx, tx, sess, f); err != nil {
				return err
			}
		}
		return cmp.Or(fn(f), f.Err())
	})
}
