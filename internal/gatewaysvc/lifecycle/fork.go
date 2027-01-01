// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

var (
	ErrBusy    = errors.New("lifecycle: another fork holds the agent")
	ErrNotHeld = errors.New("lifecycle: the fork does not hold the agent")
	ErrEnded   = errors.New("lifecycle: the fork operation has ended")
)

func checkFork(source, agentID, op string) error {
	if !ids.Valid("agt", source) {
		return invalid("source_agent_id: want an agt_ id, got %q", source)
	}
	if !ids.Valid("agt", agentID) {
		return invalid("agent_id: want an agt_ id, got %q", agentID)
	}
	if source == agentID {
		return invalid("agent_id: the fork of %s is itself", source)
	}
	if op == "" {
		return invalid("op_id: none")
	}
	return nil
}

func (s *Service) BeginFork(ctx context.Context, source, agentID, op, project string) error {
	if err := checkFork(source, agentID, op); err != nil {
		return err
	}
	err := pgx.BeginFunc(ctx, s.opts.Pool, func(tx pgx.Tx) error {
		if err := projection.LockForks(ctx, tx, source, agentID); err != nil {
			return err
		}
		ended, err := projection.ForkOpEnded(ctx, tx, op, source, agentID)
		if err != nil {
			return err
		}
		if ended {
			return fmt.Errorf("%w: %s", ErrEnded, op)
		}
		if a, err := projection.ReadAgent(ctx, tx, source); err != nil || !a.Live() {
			return cmp.Or(err, ErrNotFound)
		}
		held, err := projection.HoldFork(ctx, tx, source, op)
		if err != nil {
			return err
		}
		if !held {
			return ErrBusy
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM gw_agent_state WHERE agent_id = $1) OR EXISTS (SELECT 1 FROM gw_agents WHERE agent_id = $1)
  OR EXISTS (SELECT 1 FROM gw_events WHERE agent_id = $1)`, agentID).Scan(&exists); err != nil {
			return fmt.Errorf("lifecycle: look up the fork's agent: %w", err)
		}
		if exists {
			if a, err := projection.ReadAgent(ctx, tx, agentID); err != nil || a != nil && a.ForkingOp == op {
				return err
			}
			return invalid("agent_id: %s exists", agentID)
		}
		if err := projection.CopyAgentRows(ctx, tx, source, agentID); err != nil {
			return err
		}
		if err := directory.Copy(ctx, tx, source, agentID, nil); err != nil {
			return err
		}
		held, err = projection.HoldFork(ctx, tx, agentID, op)
		if err != nil {
			return err
		}
		if !held {
			return ErrBusy
		}
		if project != "" {
			if err := projection.SetAgentProject(ctx, tx, agentID, project); err != nil {
				return err
			}
		}
		return eventstore.MarkPending(ctx, tx, agentID, source)
	})
	if err != nil {
		return err
	}
	if err := s.opts.Store.Log(source).Change(ctx, func(tx *eventstore.Tx) error { return tx.Raise(ctx) }); err != nil {
		return err
	}
	s.log.Info("lifecycle: fork begun", "source", source, "agent_id", agentID, "op_id", op)
	return nil
}

func (s *Service) CopyLog(ctx context.Context, source, agentID, op, stop string) (map[string]string, error) {
	if err := checkFork(source, agentID, op); err != nil {
		return nil, err
	}
	if !ids.Valid("evt", stop) {
		return nil, invalid("stop_event_id: want an evt_ id, got %q", stop)
	}
	var closes []*corev1.Event
	if err := s.opts.Store.Log(agentID).Fork(ctx, eventstore.ForkOptions{
		Source: source,
		Stop:   stop,
		Rename: func(e *corev1.Event) { view.Rename(e.ProtoReflect(), agentID) },
		Check: func(ctx context.Context, tx pgx.Tx) error {
			for _, id := range []string{source, agentID} {
				if a, err := projection.ReadAgent(ctx, tx, id); err != nil || a == nil || a.ForkingOp != op {
					return cmp.Or(err, fmt.Errorf("%w: %s", ErrNotHeld, id))
				}
			}
			return nil
		},
		Copied: func(ctx context.Context, tx *eventstore.Tx) error {
			if err := projection.CopyAgentRows(ctx, tx, source, agentID); err != nil {
				return err
			}
			if err := projection.CopySessions(ctx, tx, source, agentID); err != nil {
				return err
			}
			sessions, err := projection.CopiedSessions(ctx, tx, source, agentID)
			if err != nil {
				return err
			}
			if err := directory.Copy(ctx, tx, source, agentID, sessions); err != nil {
				return err
			}
			cut, err := projection.ReadForkCut(ctx, tx, agentID)
			if err != nil {
				return err
			}
			last, err := eventstore.At(ctx, tx, agentID, tx.Head)
			if err != nil {
				return err
			}
			closes = forkCloses(cut, last.GetOccurredAt())
			if err := tx.Append(ctx, closes...); err != nil {
				return err
			}
			if cut, err = projection.ReadForkCut(ctx, tx, agentID); err == nil && len(cut.Open)+len(cut.Queued) > 0 {
				err = fmt.Errorf("lifecycle: the fork of %s left %d open turns and %d queued messages", source, len(cut.Open), len(cut.Queued))
			}
			return err
		},
	}); err != nil {
		return nil, err
	}
	sessions, err := projection.CopiedSessions(ctx, s.opts.Pool, source, agentID)
	if err != nil {
		return nil, err
	}
	if err := s.opts.Forked(ctx, source, agentID); err != nil {
		return nil, err
	}
	s.log.Info("lifecycle: fork log copied", "source", source, "agent_id", agentID, "op_id", op, "sessions", len(sessions), "closes", len(closes))
	return sessions, nil
}

func (s *Service) EndFork(ctx context.Context, agentID, op string) error {
	if op == "" {
		return invalid("op_id: none")
	}
	if err := pgx.BeginFunc(ctx, s.opts.Pool, func(tx pgx.Tx) error {
		if err := projection.LockForks(ctx, tx, agentID); err != nil {
			return err
		}
		// Lock order, as in CopyLog: gw_agents, then gw_agent_lifecycle.
		unused, err := eventstore.LockPending(ctx, tx, agentID)
		if err != nil {
			return err
		}
		ended, err := projection.EndFork(ctx, tx, agentID, op)
		if err != nil {
			return err
		}
		if err := projection.EndForkOp(ctx, tx, agentID, op, s.now()); err != nil {
			return err
		}
		if !ended || !unused {
			return nil
		}
		if err := eventstore.DropPending(ctx, tx, agentID); err != nil {
			return err
		}
		if err := directory.Purge(ctx, tx, agentID); err != nil {
			return err
		}
		return projection.Purge(ctx, tx, agentID)
	}); err != nil {
		return err
	}
	return s.opts.Store.Log(agentID).Purge(ctx)
}

func forkCloses(cut projection.ForkCut, at string) []*corev1.Event {
	var out []*corev1.Event
	for _, q := range cut.Queued {
		out = append(out, &corev1.Event{SessionId: &q.SessionID, OccurredAt: at, Data: &corev1.EventData{Data: &corev1.EventData_MessageCancelled{
			MessageCancelled: &corev1.MessageCancelledData{MessageId: q.MessageID, Reason: "stopped"}}}})
	}
	thread := projection.MainThread
	for _, o := range cut.Open {
		out = append(out, &corev1.Event{SessionId: &o.SessionID, ThreadId: &thread, TurnId: &o.TurnID, OccurredAt: at, Data: &corev1.EventData{
			Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "stopped"}}}})
	}
	return out
}
