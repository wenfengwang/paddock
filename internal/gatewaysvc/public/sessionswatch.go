// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

var (
	sessionsPoll  = 2 * time.Second
	sessionsBatch = 500
	snapshot      = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
)

// WatchAgentSessions sends the sessions of the agent, and then each that changed, as it is now.
func (s *Server) WatchAgentSessions(in *publicv1.WatchAgentSessionsRequest,
	out stream[publicv1.SessionsWatchFrame]) error {
	ctx, agent, only := out.Context(), in.GetAgentId(), narrowedTo(out.Context())
	if in.GetLimit() < 0 {
		return apierror.Invalid("limit", "want 0 or more, got %d", in.GetLimit())
	}
	events := s.Store.Log(agent).Signal(ctx)
	now, err := projection.AgentSessionChanges(ctx, s.Pool, agent, only, math.MaxInt64, new(bool), s.now())
	if err != nil {
		return err
	}
	head, away := now.Head, &now.Away
	at, err := resume(in.Since, 0, head, "sessions", agent)
	if err != nil {
		return err
	}
	here := func() *publicv1.Cursor { return Cursor(at, "sessions", agent) }
	// The last session of what changed brings the place after all of it.
	changed := func(ctx context.Context) (bool, error) {
		var changes *projection.SessionChanges
		err := pgx.BeginTxFunc(ctx, s.Pool, snapshot, func(tx pgx.Tx) (err error) {
			changes, err = projection.AgentSessionChanges(ctx, tx, agent, only, at, away, s.now())
			return err
		})
		if err != nil {
			return false, err
		}
		away = &changes.Away
		gone, left := changes.AgentDeleted || changes.Head == 0, len(changes.Sessions)
		for batch := range slices.Chunk(changes.Sessions, sessionsBatch) {
			recs, err := projection.ReadSessions(ctx, s.Pool, batch)
			if err != nil {
				return false, err
			}
			now, err := s.resources(ctx, recs)
			if err != nil {
				return false, err
			}
			for _, id := range batch {
				if left--; left == 0 {
					at = changes.Head
				}
				var frame proto.Message = &publicv1.SessionsWatchFrameSessionDeleted{SessionId: id, AgentId: agent,
					Cursor: here()}
				if len(now) > 0 && now[0].GetId() == id {
					if !gone && !now[0].GetDeleted() {
						frame = &publicv1.SessionsWatchFrameSession{Session: now[0], Cursor: here()}
					}
					now = now[1:]
				}
				if err := send(out, frame); err != nil {
					return false, err
				}
			}
		}
		if at = max(at, changes.Head); gone {
			err = eventstore.ErrDeleted
		}
		return false, err
	}
	list, after, left := projection.AgentSessions(agent, only), route.Newest, math.MaxInt
	list.Activity = in.GetOrder() == byActivity
	if in.Limit != nil {
		left = int(in.GetLimit())
	}
	var more *bool
	// Each session of the beginning has the place 0, so that a watch which is cut there begins again.
	begin := func(ctx context.Context) (bool, error) {
		n := min(left, sessionsBatch)
		recs, err := list.Read(ctx, s.Pool, after, n)
		if err != nil {
			return false, err
		}
		if more = new(len(recs) > n); *more {
			recs = recs[:n]
		}
		sessions, err := s.resources(ctx, recs)
		for _, session := range sessions {
			if err == nil {
				err = send(out, &publicv1.SessionsWatchFrameSession{Session: session, Cursor: here()})
			}
		}
		if left -= n; *more && left > 0 {
			after = list.Place(recs[n-1])
			return true, err
		}
		at = head
		return false, err
	}
	synced := func(context.Context) (bool, error) {
		return false, send(out, &publicv1.SessionsWatchFrameSynced{Cursor: here(), HasMore: more})
	}
	first := []look{begin, synced}
	if at > 0 {
		// Whether the daemon was away when the caller left, nobody knows.
		first[0], away = changed, nil
	}
	return watch(out, first, told(events, sessionsPoll, changed))
}
