// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"context"
	"hash/maphash"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// sessionWatch is what a caller of WatchSession has been told.
type sessionWatch struct {
	id    string
	turns int32
	// at is the place in the log up to which he has everything.
	at      int64
	given   map[string]uint64
	summary *publicv1.SessionSummary
	session *publicv1.Session
	live    *publicv1.SessionLive
	deleted bool
	last    *publicv1.Cursor
	// pending are the frames of a read of the view, which are sent when its transaction is over.
	pending []proto.Message
}

func (w *sessionWatch) cursor() *publicv1.Cursor { return Cursor(w.at, "watch", w.id) }

var seed = maphash.MakeSeed()

// give says whether an object is new to the caller. Of what no event says he hears only when he has the object.
func (w *sessionWatch) give(c view.Change, object proto.Message) bool {
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(object)
	key, now := string(c.Kind)+c.ID, maphash.Bytes(seed, b)
	if was, has := w.given[key]; has && was == now || !has && c.Live {
		return false
	}
	w.given[key] = now
	return true
}

func turnHead(t *publicv1.Turn) *publicv1.TurnHead {
	return &publicv1.TurnHead{Id: t.Id, ThreadId: t.ThreadId, Generation: t.Generation, Index: t.Index,
		Origin: t.Origin, Triggers: t.Triggers, HarnessTurnId: t.HarnessTurnId, State: t.State, Reason: t.Reason,
		Error: t.Error, Stats: t.Stats, Results: t.Results, StoppedBy: t.StoppedBy, StartedAt: t.StartedAt,
		EndedAt: t.EndedAt, Position: t.Position, ModelMessageStops: t.ModelMessageStops}
}

// place is the cursor of a frame, or nil for one that no event stands for.
func (w *sessionWatch) place(live bool) *publicv1.Cursor {
	if live {
		return nil
	}
	w.last = w.cursor()
	return w.last
}

// apply is told what changed in the view up to an event. The frames of stored changes carry the place before
// it, and the last of them the place after it: whoever comes back with the cursor of a frame misses nothing.
func (w *sessionWatch) apply(f *view.Fold, seq int64, changes []view.Change, ok bool) error {
	w.deleted = w.deleted || f.Deleted()
	if !ok {
		w.snapshot(f)
		return nil
	}
	told := w.summary
	w.summary, w.last = f.Summary(), nil
	changes = inOrder(f, w.id, changes)
	for _, c := range changes {
		if m := w.frame(f, c); m != nil {
			w.pending = append(w.pending, m)
		}
	}
	if (len(changes) == 0 || changes[0].Kind != view.ChangeSession) && !proto.Equal(told, w.summary) {
		w.pending = append(w.pending, &publicv1.SessionWatchFrameSession{})
	}
	if w.last != nil {
		w.at = seq
		w.last.Value = w.cursor().Value
	}
	return nil
}

func (w *sessionWatch) frame(f *view.Fold, c view.Change) proto.Message {
	switch c.Kind {
	case view.ChangeSession:
		return &publicv1.SessionWatchFrameSession{Cursor: w.place(c.Live)}
	case view.ChangeThread:
		if th, ok := f.Thread(c.ID); ok && w.give(c, th) {
			return &publicv1.SessionWatchFrameThread{Thread: th, Cursor: w.place(c.Live)}
		}
	case view.ChangeTurn:
		if t, ok := f.TurnHead(c.ID); ok && w.give(c, turnHead(t)) {
			return &publicv1.SessionWatchFrameTurn{Turn: turnHead(t), Cursor: w.place(c.Live)}
		}
	case view.ChangeTask:
		if tk, ok := f.Task(c.ID); ok && w.give(c, tk) {
			return &publicv1.SessionWatchFrameTask{Task: tk, Cursor: w.place(c.Live)}
		}
	case view.ChangeItem:
		if it, ok := f.Item(c.TurnID, c.ID); ok {
			return &publicv1.SessionWatchFrameItem{Item: it, Cursor: w.place(c.Live || it.GetState() == "streaming")}
		}
	case view.ChangeMarker:
		if m, ok := f.Marker(c.ID); ok {
			return &publicv1.SessionWatchFrameMarker{Marker: m, Cursor: w.place(false)}
		}
	case view.ChangeDelta:
		return &publicv1.SessionWatchFrameDelta{TurnId: c.TurnID, ItemId: c.ID, Append: c.Append}
	}
	return nil
}

// inOrder gives each change once: the session first, a thread before its turns, an open turn before its
// items, and an ended turn after them.
func inOrder(f *view.Fold, session string, changes []view.Change) []view.Change {
	type key struct {
		kind view.ChangeKind
		id   string
	}
	left := map[key]view.Change{}
	for _, c := range changes {
		was, again := left[key{c.Kind, c.ID}]
		c.Live = c.Live && (!again || was.Live)
		left[key{c.Kind, c.ID}] = c
	}
	out := make([]view.Change, 0, len(left))
	var put func(kind view.ChangeKind, id string)
	put = func(kind view.ChangeKind, id string) {
		c, ok := left[key{kind, id}]
		if !ok {
			return
		}
		delete(left, key{kind, id})
		turn := c.TurnID
		if kind == view.ChangeTurn {
			turn = id
		}
		thread, open := f.TurnStatus(turn)
		put(view.ChangeThread, thread)
		if open {
			put(view.ChangeTurn, turn)
		} else if kind == view.ChangeTurn {
			for _, it := range changes {
				if it.Kind == view.ChangeItem && left[key{it.Kind, it.ID}].TurnID == turn {
					put(it.Kind, it.ID)
				}
			}
		}
		out = append(out, c)
	}
	put(view.ChangeSession, session)
	for _, c := range changes {
		put(c.Kind, c.ID)
	}
	return out
}

func (w *sessionWatch) snapshot(f *view.Fold) {
	snap := snapshotOf(f, w.turns)
	w.at, w.summary, w.given = f.Head(), snap.GetSummary(), map[string]uint64{}
	w.pending = append(w.pending, &publicv1.SessionWatchFrameSnapshot{Session: snap, Cursor: snap.GetCursor()})
	shown := map[string]bool{}
	for _, t := range snap.GetTurns() {
		shown[t.GetId()] = true
		w.give(view.Change{Kind: view.ChangeTurn, ID: t.GetId()}, turnHead(t))
	}
	for _, th := range snap.GetThreads() {
		w.give(view.Change{Kind: view.ChangeThread, ID: th.GetId()}, th)
	}
	for _, tk := range snap.GetTasks() {
		w.give(view.Change{Kind: view.ChangeTask, ID: tk.GetId()}, tk)
	}
	for _, c := range f.Open() {
		if t, ok := f.TurnHead(c.ID); ok && c.Kind == view.ChangeTurn {
			w.give(c, turnHead(t))
		}
	}
	for _, c := range f.Streaming() {
		if it, ok := f.Item(c.TurnID, c.ID); ok && !shown[c.TurnID] {
			w.pending = append(w.pending, &publicv1.SessionWatchFrameItem{Item: it})
		}
	}
}

// flush sends the pending frames, with the session as it is now in those that show it.
func (s *Server) flush(ctx context.Context, w *sessionWatch, out stream[publicv1.SessionWatchFrame]) error {
	var now *publicv1.Session
	for _, m := range w.pending {
		whole, _ := m.(*publicv1.SessionWatchFrameSnapshot)
		part, _ := m.(*publicv1.SessionWatchFrameSession)
		if now == nil && (whole != nil || part != nil) {
			rec, err := s.session(ctx)
			if err != nil {
				return err
			}
			now = sessionResource(rec, w.summary)
		}
		switch {
		case whole != nil:
			describe(whole.Session, now)
			w.session, w.live = now, whole.Session.Live
		case part != nil:
			if proto.Equal(now, w.session) && !proto.Equal(part.Cursor, w.cursor()) {
				continue
			}
			w.session, part.Session = now, now
		}
		if err := send(out, m); err != nil {
			return err
		}
	}
	w.pending = nil
	return nil
}

// WatchSession sends a snapshot of a session and then what changes in it, or what changed after a cursor.
func (s *Server) WatchSession(in *publicv1.WatchSessionRequest, out stream[publicv1.SessionWatchFrame]) error {
	ctx := out.Context()
	rec, err := s.session(ctx)
	if err != nil {
		return err
	}
	log := s.Store.Log(rec.AgentID)
	events, reports := log.Signal(ctx), s.Changes.Watch(ctx, livefacts.Topic(rec.ID))
	head, err := log.Head(ctx)
	if err != nil {
		return err
	}
	since, err := resume(in.Since, -1, head.Offset, "watch", rec.ID)
	if err != nil {
		return err
	}
	v := s.views.Watch(viewOf(rec))
	w := &sessionWatch{id: rec.ID, turns: in.GetTurns(), at: since, given: map[string]uint64{}}
	var at *eventstore.Follower
	start := func(ctx context.Context) (bool, error) {
		err := v.Start(ctx, since, func(f *view.Fold, seq int64, changes []view.Change, ok bool) error {
			changes = slices.DeleteFunc(changes, func(c view.Change) bool { return c.Kind == view.ChangeDelta })
			err := w.apply(f, since, append(changes, f.Streaming()...), ok && since >= 0)
			w.at = max(seq, since)
			return err
		})
		if err != nil {
			return false, err
		}
		at = log.Follow(w.at, viewOf(rec).Filter())
		return false, s.flush(ctx, w, out)
	}
	facts := func(context.Context) (bool, error) {
		live := v.Facts()
		if live == nil || proto.Equal(live, w.live) {
			return false, nil
		}
		w.live = live
		return false, send(out, &publicv1.SessionWatchFrameLive{Live: live})
	}
	// Nobody tells that a daemon is away, so what no event says is read again from time to time.
	reported := func(ctx context.Context) (bool, error) {
		err := v.Refresh(ctx, w.apply)
		if err == nil {
			err = s.flush(ctx, w, out)
		}
		if err != nil {
			return false, err
		}
		return facts(ctx)
	}
	synced := func(context.Context) (bool, error) {
		err := send(out, &publicv1.SessionWatchFrameSynced{Cursor: w.cursor()})
		if err == nil && w.deleted {
			err = eventstore.ErrDeleted
		}
		return false, err
	}
	next := func(ctx context.Context) (bool, error) {
		items, more, err := at.Look(ctx)
		for _, it := range items {
			switch {
			case err != nil:
			case it.Live != nil:
				err = v.Live(it.Live.Event, w.apply)
			case it.Event != nil && it.Event.Seq > v.Seen():
				err = v.Refresh(ctx, w.apply)
			}
			if err == nil {
				err = s.flush(ctx, w, out)
			}
			if err == nil && (w.deleted || it.Event != nil && ends(rec.ID, it.Event)) {
				err = eventstore.ErrDeleted
			}
		}
		return more, err
	}
	return watch(out, []look{start, facts, synced}, told(events, s.Poll, next), told(reports, statePoll, reported))
}
