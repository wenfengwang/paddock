// SPDX-License-Identifier: AGPL-3.0-only

package viewstore

import (
	"context"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// catchUp is how many changes a watch sends one by one: with more it sends
// the session anew (264 section 4.3).
const catchUp = 500

// Watch follows one session's view. Its first read, a resume, the next event
// and a gap are one step: what changed after an event, read in one snapshot.
type Watch struct {
	s    *Store
	sess Session
	fold *view.Fold
}

type Apply func(f *view.Fold, seq int64, changes []view.Change, ok bool) error

func (s *Store) Watch(sess Session) *Watch { return &Watch{s: s, sess: sess} }

func (w *Watch) Seen() int64 { return w.fold.Head() }

// Facts are the live facts of the last step.
func (w *Watch) Facts() *publicv1.SessionLive { return w.fold.Live() }

func (w *Watch) step(ctx context.Context, after int64, fn func(tx pgx.Tx, f *view.Fold, changes []view.Change, ok bool) error) error {
	return w.s.tx(ctx, func(tx pgx.Tx) error {
		f, err := projection.LoadView(ctx, tx, w.sess.ID, after, w.s.now())
		if err != nil {
			return err
		}
		if w.fold != nil {
			f.Adopt(w.fold)
		}
		var changes []view.Change
		ok := true
		if f.Head() > after {
			changes, ok = f.Since(after, catchUp)
		}
		if err := f.Err(); err != nil {
			return err
		}
		if err := fn(tx, f, changes, ok); err != nil {
			return err
		}
		if err := f.Err(); err != nil {
			return err
		}
		projection.Detach(ctx, w.s.db, f)
		w.fold = f
		return nil
	})
}

func (w *Watch) Start(ctx context.Context, since int64, fn Apply) error {
	after := since
	if since < 0 {
		after = latest
	}
	return w.step(ctx, after, func(tx pgx.Tx, f *view.Fold, changes []view.Change, ok bool) error {
		live, err := w.s.liveFrames(ctx, tx, w.sess, f)
		if err != nil {
			return err
		}
		if since >= 0 {
			changes = append(append(append(changes, live...), f.Open()...), f.QueueChanges()...)
			changes = append(changes, view.Change{Kind: view.ChangeSession, ID: w.sess.ID})
		}
		return fn(f, f.Head(), changes, ok)
	})
}

// Refresh takes what is new in the log, and what no event says.
func (w *Watch) Refresh(ctx context.Context, fn Apply) error {
	return w.step(ctx, w.Seen(), func(_ pgx.Tx, f *view.Fold, changes []view.Change, ok bool) error {
		if len(changes) > 0 {
			changes = append(changes, view.Change{Kind: view.ChangeSession, ID: w.sess.ID})
		}
		return fn(f, f.Head(), append(changes, f.News(w.fold)...), ok)
	})
}

func (w *Watch) Live(e *corev1.Event, fn Apply) error {
	changes := w.fold.Apply(e)
	if err := w.fold.Err(); err != nil || len(changes) == 0 {
		return err
	}
	return fn(w.fold, w.Seen(), changes, true)
}
