// SPDX-License-Identifier: AGPL-3.0-only

package projection

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
)

var ErrNoView = errors.New("projection: no such session's view")

// viewSource reads a session's view: rows from gw_view_objects, and what the events show from the log.
type viewSource struct {
	ctx            context.Context
	q              Querier
	agent, session string
	err            error
}

// Detach has a view read on from q, after the transaction it was loaded in.
func Detach(ctx context.Context, q Querier, f *view.Fold) {
	src := *f.Source().(*viewSource)
	src.ctx, src.q = ctx, q
	f.Bind(&src)
}

func (s *viewSource) Err() error { return s.err }

func collect[T any](s *viewSource, what string, scan pgx.RowToFunc[T], sql string, args ...any) []T {
	if s.err != nil {
		return nil
	}
	rows, err := s.q.Query(s.ctx, sql, args...)
	if err == nil {
		var out []T
		if out, err = pgx.CollectRows(rows, scan); err == nil {
			return out
		}
	}
	s.err = fmt.Errorf("projection: read %s of %s: %w", what, s.session, err)
	return nil
}

const objectColumns = `kind, id, parent, start, seq, open, data`

func (s *viewSource) Row(kind view.ChangeKind, id string) (view.Row, bool) {
	rows := collect(s, "an object", pgx.RowToStructByPos[view.Row],
		`SELECT `+objectColumns+` FROM gw_view_objects WHERE session_id = $1 AND kind = $2 AND id = $3`, s.session, kind, id)
	if len(rows) == 0 {
		return view.Row{}, false
	}
	return rows[0], true
}

func (s *viewSource) Rows(kind view.ChangeKind, parents []string, from, before int64, limit int) []view.Row {
	return collect(s, "a list", pgx.RowToStructByPos[view.Row], `SELECT o.* FROM unnest($3::text[]) p CROSS JOIN LATERAL (
  SELECT `+objectColumns+` FROM gw_view_objects WHERE session_id = $1 AND (parent, kind, start) >= (p, $2, $4) AND (parent, kind, start) < (p, $2, $5)
  ORDER BY parent DESC, kind DESC, start DESC LIMIT (SELECT nullif($6, 0))) o`,
		s.session, kind, parents, from, cmp.Or(before, math.MaxInt64), limit)
}

func (s *viewSource) Shown(types, turns []string, upTo int64) []*corev1.Event {
	return collect(s, "turns", eventstore.Scan, `SELECT `+eventstore.Columns+` FROM unnest($3::text[]) p CROSS JOIN LATERAL (
  SELECT seq, event FROM gw_events WHERE agent_id = $1 AND session_id = $2 AND (place, seq) > (p, 0) AND (place, seq) <= (p, $5) AND type = ANY($4)
  ORDER BY place, seq) e ORDER BY e.seq`, s.agent, s.session, turns, types, upTo)
}

func (s *viewSource) Between(after, upTo int64, loose bool, limit int) []*corev1.Event {
	return s.events(view.ShownTypes(), after, upTo, loose, limit)
}

// events reads the session's events after one and up to another and the agent's
// own that change its view, of some types or of all. The first ones of a limit
// are whole. As in queueSessions, the position is compared as one with what
// only a single index has before it; and a limit that the database cannot see
// keeps it to the index's order: it would rather read all and sort when it
// takes them for few.
func (s *viewSource) events(types []string, after, upTo int64, loose bool, limit int) []*corev1.Event {
	return collect(s, "events", eventstore.Scan, `SELECT * FROM (
  (SELECT `+eventstore.Columns+` FROM gw_events e WHERE e.agent_id = $1 AND (e.session_id, e.seq) > ($2, $3) AND (e.session_id, e.seq) <= ($2, $4)
     AND NOT $6 AND ($5::text[] IS NULL OR e.type = ANY($5)) ORDER BY e.session_id, e.seq LIMIT (SELECT nullif($7, 0)))
  UNION ALL
  (SELECT `+eventstore.Columns+` FROM gw_events e WHERE e.agent_id = $1 AND e.session_id = $2 AND (e.place, e.seq) > ('', $3) AND (e.place, e.seq) <= ('', $4)
     AND $6 AND e.type = ANY($5) ORDER BY e.place, e.seq)
  UNION ALL
  SELECT `+eventstore.Columns+` FROM unnest($8::text[]) t CROSS JOIN LATERAL (SELECT seq, event FROM gw_events
     WHERE agent_id = $1 AND (type, seq) > (t, $3) AND (type, seq) <= (t, $4) ORDER BY type, seq LIMIT (SELECT nullif($7, 0))) e
     WHERE $5::text[] IS NULL OR t = ANY($5)) x ORDER BY 1`,
		s.agent, s.session, after, upTo, types, loose, limit, view.AgentLevelTypes())
}

type session struct {
	*view.Fold
	src *viewSource
	// anew says that the stored rows are not the fold's: an append writes all.
	anew  bool
	taken int
}

func newSession(ctx context.Context, q Querier, agentID, id string) *session {
	src := &viewSource{ctx: ctx, q: q, agent: agentID, session: id}
	return &session{Fold: view.Open(id, src), src: src}
}

func (s *session) take(own []*corev1.Event) {
	for ; s.taken < len(own); s.taken++ {
		if own[s.taken].GetSeq() > s.Head() {
			s.Record(own[s.taken])
		}
	}
}

// loading is what a batch reads of sessions: their rows, and by agent the
// events since then that no session's row is written for.
type loading struct {
	rows map[string][]view.Row
	own  map[string][]*corev1.Event
}

// queueSessions reads the open rows and the ones changed after an event. Of
// the agents' own events it reads the last of each type and the last that put
// the sandbox to sleep and, for a session with something open, the first of
// each type that kills: those between change nothing more, so an idle session
// costs the same however often its agent slept. A list leaves out the sessions
// that they change nothing in.
//
// The type and the position are compared as one: compared apart, statistics
// taken beside a large write have the database read an agent's whole log for
// each type.
func queueSessions(b *pgx.Batch, ids []string, after, before int64, list bool) *loading {
	l := &loading{rows: map[string][]view.Row{}, own: map[string][]*corev1.Event{}}
	type row struct {
		Session string
		view.Row
	}
	b.Queue(`SELECT session_id, 'session', session_id, agent_id, fold::bigint, last_seq, NOT deleted, state FROM gw_sessions WHERE session_id = ANY($1)
UNION ALL SELECT session_id, `+objectColumns+` FROM gw_view_objects WHERE session_id = ANY($1) AND open
UNION ALL SELECT session_id, `+objectColumns+` FROM gw_view_objects WHERE session_id = ANY($1) AND seq > $2 AND NOT open`,
		ids, after).Query(func(rows pgx.Rows) error {
		var r row
		_, err := pgx.ForEachRow(rows, []any{&r.Session, &r.Kind, &r.ID, &r.Parent, &r.Start, &r.Seq, &r.Open, &r.Data}, func() error {
			l.rows[r.Session] = append(l.rows[r.Session], r.Row)
			r.Data = nil
			return nil
		})
		return err
	})
	b.Queue(`WITH s AS (SELECT agent_id, last_seq AS seq, EXISTS (SELECT 1 FROM gw_view_objects o WHERE o.session_id = g.session_id AND o.open AND o.parent <> 'main') AS open
  FROM gw_sessions g WHERE session_id = ANY($1)), a AS (SELECT agent_id, min(seq) AS seq FROM s WHERE open OR NOT $2 GROUP BY agent_id)
SELECT `+eventstore.Columns+` FROM (
  SELECT a.agent_id, (SELECT seq FROM gw_events WHERE agent_id = a.agent_id AND (type, seq) > (t, a.seq) AND (type, seq) < (t, $4) ORDER BY type DESC, seq DESC LIMIT 1) AS seq FROM a, unnest($3::text[]) t
  UNION SELECT s.agent_id, (SELECT seq FROM gw_events WHERE agent_id = s.agent_id AND (type, seq) > (t, s.seq) AND (type, seq) < (t, $4) ORDER BY type, seq LIMIT 1) FROM s, unnest($5::text[]) t WHERE open
  UNION SELECT agent_id, slept_seq FROM a JOIN gw_agent_state USING (agent_id) WHERE slept_seq > a.seq AND slept_seq < $4
) x CROSS JOIN LATERAL (SELECT * FROM gw_events WHERE agent_id = x.agent_id AND seq = x.seq OFFSET 0) e ORDER BY e.agent_id, e.seq`,
		ids, list, view.AgentLevelTypes(), before, view.ChildKillTypes()).Query(func(rows pgx.Rows) error {
		events, err := pgx.CollectRows(rows, eventstore.Scan)
		for _, e := range events {
			l.own[e.AgentId] = append(l.own[e.AgentId], e)
		}
		return err
	})
	return l
}

func (l *loading) session(ctx context.Context, q Querier, id string) (*session, error) {
	rows := l.rows[id]
	i := slices.IndexFunc(rows, func(r view.Row) bool { return r.Kind == view.ChangeSession })
	if i < 0 {
		return nil, nil
	}
	s := newSession(ctx, q, rows[i].Parent, id)
	f, err := view.Load(id, rows, s.src)
	if err == nil {
		s.Fold = f
		return s, nil
	}
	s.anew = true
	return s, s.follow(rows[i].Seq)
}

// follow folds the log on to an event, a page at a time.
func (s *session) follow(upTo int64) error {
	const page = 500
	for after := s.Head(); after < upTo; {
		events := s.src.events(nil, after, upTo, false, page)
		if after = upTo; len(events) >= page {
			events = events[:page]
			after = events[page-1].Seq
		}
		for _, e := range events {
			s.Record(e)
		}
	}
	return s.src.err
}

func (s *session) store(b *pgx.Batch) error {
	id := s.src.session
	if s.anew {
		b.Queue(`DELETE FROM gw_view_objects WHERE session_id = $1`, id)
	}
	rows, err := s.Take()
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Kind != view.ChangeSession {
			b.Queue(`INSERT INTO gw_view_objects (session_id, agent_id, `+objectColumns+`) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (session_id, kind, id) DO UPDATE SET parent = excluded.parent, start = excluded.start, seq = excluded.seq, open = excluded.open, data = excluded.data`,
				id, s.src.agent, r.Kind, r.ID, r.Parent, r.Start, r.Seq, r.Open, r.Data)
			continue
		}
		b.Queue(`UPDATE gw_sessions SET fold = $2, state = $3, last_seq = $4, deleted = NOT $5, last_activity_at = $6 WHERE session_id = $1`,
			id, r.Start, r.Data, r.Seq, r.Open, s.LastActivityAt())
	}
	return nil
}

// loadSessions sends a batch, with what else may be in it, and gives the sessions that can be read.
func loadSessions(ctx context.Context, q Querier, b *pgx.Batch, ids []string, after int64, list bool) (map[string]*session, error) {
	l := queueSessions(b, ids, after, math.MaxInt64, list)
	if err := q.SendBatch(ctx, b).Close(); err != nil {
		return nil, fmt.Errorf("projection: read views: %w", err)
	}
	out := make(map[string]*session, len(ids))
	var unreadable error
	for _, id := range ids {
		s, err := l.session(ctx, q, id)
		switch {
		case errors.Is(err, eventstore.ErrUnreadable):
			unreadable = errors.Join(unreadable, err)
			continue
		case err != nil:
			return nil, err
		case s != nil:
			s.take(l.own[s.src.agent])
			out[id] = s
		}
	}
	return out, unreadable
}

// LoadView opens a session as it is shown, with what no event says of it.
func LoadView(ctx context.Context, q Querier, id string, after int64, now time.Time) (*view.Fold, error) {
	folds, err := loadViews(ctx, q, []string{id}, after, false, now)
	if err == nil && folds[id] == nil {
		err = ErrNoView
	}
	return folds[id], err
}

// ListViews opens what a list shows of its sessions. A session whose log
// cannot be read is left out, and is what the error is about.
func ListViews(ctx context.Context, q Querier, ids []string, now time.Time) (map[string]*view.Fold, error) {
	return loadViews(ctx, q, ids, math.MaxInt64, true, now)
}

func loadViews(ctx context.Context, q Querier, ids []string, after int64, list bool, now time.Time) (map[string]*view.Fold, error) {
	b := &pgx.Batch{}
	beside := livefacts.Queue(b, ids, list, now)
	sessions, err := loadSessions(ctx, q, b, ids, after, list)
	if sessions == nil {
		return nil, err
	}
	out := make(map[string]*view.Fold, len(sessions))
	for id, s := range sessions {
		s.Show(beside[id])
		out[id] = s.Fold
	}
	return out, err
}

type OldSession struct {
	AgentID, SessionID string
	head               int64
}

func OldSessions(ctx context.Context, q Querier) ([]OldSession, error) {
	rows, err := q.Query(ctx, `SELECT agent_id, session_id, last_seq FROM gw_sessions WHERE fold <> $1 ORDER BY last_activity_at DESC`, view.Version)
	if err == nil {
		var list []OldSession
		if list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (o OldSession, err error) {
			return o, r.Scan(&o.AgentID, &o.SessionID, &o.head)
		}); err == nil {
			return list, nil
		}
	}
	return nil, fmt.Errorf("projection: list old sessions: %w", err)
}

// Renew folds the session from its log and writes its state. Under the log's lock it folds only what the session took in the
// meantime: a long log does not hold the agent's appends.
func (o OldSession) Renew(ctx context.Context, q Querier, store *eventstore.Store) error {
	s := newSession(ctx, q, o.AgentID, o.SessionID)
	s.anew = true
	if err := s.follow(o.head); err != nil {
		return err
	}
	return store.Log(o.AgentID).Change(ctx, func(tx *eventstore.Tx) error {
		var version int
		var head int64
		err := tx.QueryRow(ctx, `SELECT fold, last_seq FROM gw_sessions WHERE session_id = $1`, o.SessionID).Scan(&version, &head)
		if err != nil || version == view.Version {
			return err
		}
		s.src.q = tx
		if err := s.follow(head); err != nil {
			return err
		}
		b := &pgx.Batch{}
		if err := s.store(b); err != nil {
			return err
		}
		return tx.SendBatch(ctx, b).Close()
	})
}
