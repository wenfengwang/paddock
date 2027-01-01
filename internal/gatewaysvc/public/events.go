// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

// logView is what a request reads of an agent's log: all of it, or what one session sees.
type logView struct {
	agentID, session string
	filter           eventstore.Filter
	deleted          bool
}

func (s *Server) logView(ctx context.Context, session, types string) (*logView, error) {
	if strings.ContainsFunc(types, unicode.IsControl) {
		return nil, apierror.Invalid("types", "event types are printable")
	}
	v := &logView{agentID: route.Of(ctx).Agent, session: session}
	v.filter.Types = strings.FieldsFunc(types, func(r rune) bool { return r == ',' || r == ' ' })
	slices.Sort(v.filter.Types)
	if session == "" {
		return v, nil
	}
	var rec *projection.Session
	var err error
	if ids.Valid("ses", session) {
		rec, err = projection.ReadSession(ctx, s.Pool, session)
	}
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.AgentID != v.agentID {
		return nil, apierror.NotFound("no session %s", session)
	}
	v.filter.SessionID, v.filter.AgentLevelAfter, v.deleted = &rec.ID, &rec.CreatedSeq, rec.Deleted
	return v, nil
}

func (s *Server) ListSessionEvents(ctx context.Context,
	in *publicv1.ListSessionEventsRequest) (*publicv1.EventPage, error) {
	return s.ListEvents(ctx, &publicv1.ListEventsRequest{Session: &in.SessionId, Types: in.Types,
		After: in.After, Before: in.Before, Limit: new(int32(in.GetLimit())), Cursor: in.Cursor})
}

func (s *Server) ListEvents(ctx context.Context, in *publicv1.ListEventsRequest) (*publicv1.EventPage, error) {
	v, err := s.logView(ctx, in.GetSession(), in.GetTypes())
	if err != nil {
		return nil, err
	}
	of := []string{"events", v.agentID, v.session, strings.Join(slices.Compact(slices.Clone(v.filter.Types)), ",")}
	opts := eventstore.ReadOptions{After: in.GetAfter(), Limit: int(in.GetLimit()), Filter: v.filter}
	backward := in.Before != nil
	switch {
	case in.Cursor != nil && (in.After != nil || backward):
		return nil, apierror.Invalid("cursor", "a cursor takes the place of after and before")
	case in.After != nil && backward:
		return nil, apierror.Invalid("before", "a page reads after a seq or before one, not both")
	case in.Cursor != nil:
		at, err := goesOn(in.Cursor, 0, of...)
		if err != nil {
			return nil, err
		}
		if backward = at < 0; backward {
			opts.Before = -at
		} else {
			opts.After = at
		}
	case in.GetBefore() == "head":
		opts.Before = math.MaxInt64
	case backward:
		if opts.Before, err = strconv.ParseInt(in.GetBefore(), 10, 64); err != nil || opts.Before < 1 {
			return nil, apierror.Invalid("before", "want a seq above 0, or head")
		}
	}
	page := &publicv1.EventPage{}
	var more bool
	if page.Data, more, err = s.Store.Log(v.agentID).Read(ctx, opts); err != nil {
		return nil, err
	}
	if n := len(page.Data); more && n > 0 {
		at := page.Data[n-1].Seq
		if backward {
			at = -page.Data[0].Seq
		}
		page.NextCursor = Cursor(at, of...)
	}
	return page, nil
}

func ends(sessionID string, e *corev1.Event) bool {
	return e.Type == "agent.lifecycle.deleted" ||
		e.Type == "session.lifecycle.deleted" && sessionID != "" && e.GetSessionId() == sessionID
}

func (s *Server) Stream(in *publicv1.StreamRequest, out stream[publicv1.StreamFrame]) error {
	return s.streamLog(in.GetSession(), in.GetTypes(), in.GetAfter(), out)
}

func (s *Server) StreamSession(in *publicv1.StreamSessionRequest, out stream[publicv1.StreamFrame]) error {
	return s.streamLog(in.GetSessionId(), in.GetTypes(), in.GetAfter(), out)
}

// streamLog sends the stored events after a seq, then synced, then what comes: stored events, and live ones
// between them.
func (s *Server) streamLog(session, types string, after int64, out stream[publicv1.StreamFrame]) error {
	ctx := out.Context()
	v, err := s.logView(ctx, session, types)
	if err != nil {
		return err
	}
	log := s.Store.Log(v.agentID)
	signal := log.Signal(ctx)
	wanted := v.filter.Types
	if len(wanted) > 0 {
		v.filter.Types = append(slices.Clone(wanted), "agent.lifecycle.deleted", "session.lifecycle.deleted")
	}
	at, synced := log.Follow(after, v.filter), false
	next := func(ctx context.Context) (bool, error) {
		items, more, err := at.Look(ctx)
		if err != nil {
			return false, err
		}
		sync := func() error {
			synced = true
			return send(out, &publicv1.StreamSynced{Seq: at.At})
		}
		for _, it := range items {
			var f *publicv1.StreamFrame
			switch {
			case it.Live != nil:
				f = &publicv1.StreamFrame{Frame: &publicv1.StreamFrame_Live{Live: it.Live.Event}}
			case len(wanted) == 0 || slices.Contains(wanted, it.Event.Type):
				f = &publicv1.StreamFrame{Frame: &publicv1.StreamFrame_Event{Event: it.Event}}
			}
			if it.Event == nil && !synced {
				err = sync()
			}
			if err == nil && f != nil {
				err = out.Send(f)
			}
			if err == nil && it.Event != nil && ends(session, it.Event) {
				err = eventstore.ErrDeleted
			}
			if err != nil {
				return false, err
			}
		}
		if !more && !synced {
			err = sync()
		}
		if err == nil && !more && v.deleted {
			err = eventstore.ErrDeleted
		}
		return more, err
	}
	return watch(out, []look{next}, told(signal, s.Poll, next))
}
