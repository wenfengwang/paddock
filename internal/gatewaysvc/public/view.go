// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"cmp"
	"context"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/viewstore"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func viewOf(rec *projection.Session) viewstore.Session {
	return viewstore.Session{AgentID: rec.AgentID, ID: rec.ID, CreatedSeq: rec.CreatedSeq}
}

// readOne reads one object of the call's session, with what streams right now if live asks for it.
func readOne[T any](ctx context.Context, s *Server, live bool, what, id string,
	get func(f *view.Fold, id string) (T, bool)) (out T, err error) {
	rec, err := s.session(ctx)
	if err != nil {
		return out, err
	}
	err = s.views.View(ctx, viewOf(rec), live, func(f *view.Fold) error {
		var ok bool
		if out, ok = get(f, id); !ok {
			return apierror.NotFound("no such %s", what)
		}
		return nil
	})
	return out, err
}

func (s *Server) GetTurn(ctx context.Context, in *publicv1.GetTurnRequest) (*publicv1.Turn, error) {
	return readOne(ctx, s, true, "turn", in.GetTurnId(), (*view.Fold).Turn)
}

func (s *Server) GetThread(ctx context.Context, in *publicv1.GetThreadRequest) (*publicv1.Thread, error) {
	return readOne(ctx, s, false, "thread", in.GetThreadId(), (*view.Fold).Thread)
}

func (s *Server) GetTask(ctx context.Context, in *publicv1.GetTaskRequest) (*publicv1.Task, error) {
	return readOne(ctx, s, false, "task", in.GetTaskId(), (*view.Fold).Task)
}

func (s *Server) GetSessionHistory(ctx context.Context,
	in *publicv1.GetSessionHistoryRequest) (*publicv1.TurnPage, error) {
	id, thread := in.GetSessionId(), cmp.Or(in.GetThreadId(), "main")
	before, err := goesOn(in.Cursor, 0, "turns", id, thread)
	if err != nil {
		return nil, err
	}
	select {
	case s.history <- struct{}{}:
		defer func() { <-s.history }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return readOne(ctx, s, true, "thread", thread, func(f *view.Fold, thread string) (*publicv1.TurnPage, bool) {
		p, ok := f.History(thread, before, int(in.GetLimit()))
		page := &publicv1.TurnPage{Turns: p.Turns, Items: p.Items, Markers: p.Markers, Threads: p.Threads,
			Tasks: p.Tasks}
		if p.Earlier > 0 {
			page.NextCursor = Cursor(p.Earlier, "turns", id, thread)
		}
		return page, ok
	})
}

// children reads a page of the session's threads or tasks, whose cursors name the list.
func children[T any](ctx context.Context, s *Server, list string, c *publicv1.Cursor, limit int32,
	read func(f *view.Fold, before int64, limit int) ([]T, int64)) (page []T, next *publicv1.Cursor, err error) {
	id := route.Of(ctx).Session
	before, err := goesOn(c, 0, list, id)
	if err != nil {
		return nil, nil, err
	}
	page, err = readOne(ctx, s, false, list, id, func(f *view.Fold, id string) ([]T, bool) {
		page, last := read(f, before, int(limit))
		if last > 0 {
			next = Cursor(last, list, id)
		}
		return page, true
	})
	return page, next, err
}

func (s *Server) ListThreads(ctx context.Context, in *publicv1.ListThreadsRequest) (*publicv1.ThreadPage, error) {
	page, next, err := children(ctx, s, "threads", in.GetCursor(), in.GetLimit(), (*view.Fold).ThreadList)
	return &publicv1.ThreadPage{Data: page, NextCursor: next}, err
}

func (s *Server) ListTasks(ctx context.Context, in *publicv1.ListTasksRequest) (*publicv1.TaskPage, error) {
	page, next, err := children(ctx, s, "tasks", in.GetCursor(), in.GetLimit(), (*view.Fold).TaskList)
	return &publicv1.TaskPage{Data: page, NextCursor: next}, err
}

func (s *Server) GetSessionView(ctx context.Context,
	in *publicv1.GetSessionViewRequest) (*publicv1.SessionSnapshot, error) {
	rec, err := s.session(ctx)
	if err != nil {
		return nil, err
	}
	var snap *publicv1.SessionSnapshot
	err = s.views.View(ctx, viewOf(rec), true, func(f *view.Fold) error {
		snap = snapshotOf(f, in.GetTurns())
		return nil
	})
	if err != nil {
		return nil, err
	}
	describe(snap, sessionResource(rec, nil))
	return snap, nil
}

// snapshotOf gives the latest turns of a session, without the fields of the session itself.
func snapshotOf(f *view.Fold, turns int32) *publicv1.SessionSnapshot {
	snap, earlier := f.Snapshot(int(turns))
	if earlier > 0 {
		snap.NextCursor = Cursor(earlier, "turns", snap.Id, "main")
	}
	snap.Cursor = Cursor(f.Head(), "watch", snap.Id)
	return snap
}

func describe(snap *publicv1.SessionSnapshot, res *publicv1.Session) {
	snap.AgentId, snap.ExternalId, snap.Harness, snap.Cwd = res.AgentId, res.ExternalId, res.Harness, res.Cwd
	snap.Metadata, snap.Config, snap.CreatedAt, snap.Deleted = res.Metadata, res.Config, res.CreatedAt, res.Deleted
}

func (s *Server) GetAgentHarnesses(ctx context.Context,
	in *publicv1.GetAgentHarnessesRequest) (*publicv1.AgentHarnesses, error) {
	return livefacts.Harnesses(ctx, s.Pool, in.GetAgentId(), control.Harnesses)
}
