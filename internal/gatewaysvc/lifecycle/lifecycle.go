// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const (
	DefaultWorkDeadline = 5 * time.Second
	DefaultSweep        = 30 * time.Second
	inboxIdle           = 30 * time.Second
	updateSettle        = 30 * time.Second
	longestGap          = time.Minute // between two hang sweeps
)

type Options struct {
	Store        *eventstore.Store
	Pool         *pgxpool.Pool
	Link         *link.Server
	Runtime      svcv1.RuntimeClient
	Now          func() time.Time
	WorkDeadline time.Duration
	Sweep        time.Duration
	Logger       *slog.Logger
	// Purge deletes a deleted agent's log and every row the gateway keeps
	// for it, and answers a gRPC status.
	Purge func(ctx context.Context, agentID string) error
	// Forked makes the first commit of a fork's own once it has the source's
	// log. It is repeated until it succeeds, and answers a gRPC status.
	Forked func(ctx context.Context, source, agentID string) error
}

type Service struct {
	opts Options
	log  *slog.Logger

	// swept is the last hang sweep, if it went through, and watching the first of those that did without a gap.
	swept, watching time.Time
}

func New(opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.WorkDeadline <= 0 {
		opts.WorkDeadline = DefaultWorkDeadline
	}
	if opts.Sweep <= 0 {
		opts.Sweep = DefaultSweep
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Service{opts: opts, log: opts.Logger}
}

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

// Run sweeps until ctx ends. A sweep that waits for a daemon holds up no other.
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for name, sweep := range map[string]func(context.Context) error{"sleep": s.SleepSweep, "wake": s.WakeSweep, "hang": s.HangSweep} {
		wg.Go(func() {
			t := time.NewTicker(s.opts.Sweep)
			defer t.Stop()
			for ctx.Err() == nil {
				if err := sweep(ctx); err != nil && ctx.Err() == nil {
					s.log.Warn("lifecycle: "+name+" sweep", "error", err)
				}
				select {
				case <-ctx.Done():
				case <-t.C:
				}
			}
		})
	}
	wg.Wait()
}

// Wake asks for an agent's sandbox. When it is awake and no daemon answers in it, the runtime looks what is with it.
func (s *Service) Wake(ctx context.Context, agentID, trigger, cause string) {
	if s.ask(ctx, demand{agentID, trigger, cause}, false) {
		go s.probe(context.WithoutCancel(ctx), agentID)
	}
}

func (s *Service) probe(ctx context.Context, agentID string) {
	ctx, cancel := context.WithTimeout(ctx, 2*s.opts.WorkDeadline)
	defer cancel()
	work, err := s.opts.Link.Work(ctx, agentID, time.Now().Add(s.opts.WorkDeadline))
	if err != nil {
		s.log.Warn("lifecycle: ask the daemon for its work", "agent_id", agentID, "error", err)
		return
	}
	if work != nil {
		return
	}
	if _, err := s.opts.Runtime.ProbeSandbox(ctx, &svcv1.ProbeSandboxRequest{AgentId: agentID}); err != nil {
		s.log.Warn("lifecycle: probe the sandbox of a silent daemon", "agent_id", agentID, "error", err)
	}
}

type demand struct{ Agent, Trigger, Cause string }

const demandPage = 500

const demanding = `SELECT DISTINCT ON (w.agent_id) w.agent_id, w.trigger, w.cause FROM (
  SELECT o.agent_id, 'message' AS trigger, e.id AS cause, 0 AS rank, o.seq, o.parent <> '' AS answer FROM gw_view_objects o
    JOIN gw_agent_state sa ON sa.agent_id = o.agent_id JOIN gw_events e ON e.agent_id = o.agent_id AND e.seq = o.seq
    WHERE o.open AND o.kind = 'item' AND (o.parent = '' OR o.seq > greatest(o.start, sa.slept_seq))
  UNION ALL
  SELECT e.agent_id, 'inbox', coalesce(e.received_event, ''), 1, (extract(epoch FROM e.received_at) * 1000)::bigint, false FROM gw_inbox_events e WHERE e.status IN ('queued', 'running')
  UNION ALL
  SELECT n.agent_id, 'inbox', '', 2, 0, false FROM gw_inbox_entries n WHERE n.status = 'open' AND n.kind = '' AND n.load_error = ''
) w JOIN gw_agent_state a ON a.agent_id = w.agent_id WHERE NOT a.deleted AND `

// demands are the agents with something that needs their sandbox, and what each wakes for.
func demands(ctx context.Context, q projection.Querier, where string, args ...any) ([]demand, error) {
	rows, err := q.Query(ctx, demanding+where, args...)
	if err != nil {
		return nil, fmt.Errorf("lifecycle: agents with work: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[demand])
	if err != nil {
		return nil, fmt.Errorf("lifecycle: agents with work: %w", err)
	}
	return found, nil
}

func (s *Service) WakeSweep(ctx context.Context) error {
	for after := ""; ; {
		found, err := demands(ctx, s.opts.Pool, `w.agent_id > $1 ORDER BY w.agent_id, w.rank, w.seq LIMIT $2`, after, demandPage)
		if err != nil || len(found) == 0 {
			return err
		}
		agentIDs := make([]string, len(found))
		for i, d := range found {
			agentIDs[i] = d.Agent
		}
		resp, err := s.opts.Runtime.GetSandboxStates(ctx, &svcv1.GetSandboxStatesRequest{AgentIds: agentIDs})
		if err != nil {
			return fmt.Errorf("lifecycle: sandbox states: %w", err)
		}
		for _, d := range found {
			if st, ok := resp.GetStates()[d.Agent]; ok && st != "sleeping" {
				continue
			}
			s.ask(ctx, d, true)
		}
		if len(found) < demandPage {
			return nil
		}
		after = agentIDs[len(agentIDs)-1]
	}
}

func (s *Service) ask(ctx context.Context, d demand, retry bool) bool {
	_, err := s.opts.Runtime.Wake(ctx, &svcv1.WakeRequest{AgentId: d.Agent, Trigger: d.Trigger, Cause: d.Cause, Retry: retry})
	if err != nil {
		s.log.Warn("lifecycle: wake failed", "agent_id", d.Agent, "trigger", d.Trigger, "cause", d.Cause, "error", err)
	}
	return err == nil
}

// EventWaits asks for a wake when an event of the inbox waits and no daemon is there to take it.
func (s *Service) EventWaits(ctx context.Context, agentID string) {
	found, err := demands(ctx, s.opts.Pool, `w.agent_id = $1 AND w.trigger = 'inbox' AND NOT EXISTS (
  SELECT 1 FROM gw_links JOIN gw_agent_lifecycle USING (agent_id) WHERE agent_id = $1 AND disconnected_since IS NULL AND NOT delivery_paused)
ORDER BY w.agent_id, w.rank, w.seq`, agentID)
	if err != nil {
		s.log.Warn("lifecycle: look for an event that waits", "agent_id", agentID, "error", err)
	}
	for _, d := range found {
		s.ask(ctx, d, false)
	}
}

// awake are the sandboxes that the runtime holds awake.
func (s *Service) awake(ctx context.Context) ([]*svcv1.AwakeSandbox, error) {
	resp, err := s.opts.Runtime.ListAwakeSandboxes(ctx, &svcv1.ListAwakeSandboxesRequest{})
	if err != nil {
		return nil, fmt.Errorf("lifecycle: awake sandboxes: %w", err)
	}
	return resp.GetSandboxes(), nil
}

func (s *Service) SleepSweep(ctx context.Context) error {
	sandboxes, err := s.awake(ctx)
	if err != nil {
		return err
	}
	awake, due := make([]string, len(sandboxes)), []string{}
	for i, sb := range sandboxes {
		awake[i] = sb.GetAgentId()
	}
	rows, err := s.opts.Pool.Query(ctx, `SELECT agent_id FROM gw_agent_state JOIN gw_links USING (agent_id) JOIN gw_agent_lifecycle USING (agent_id)
WHERE agent_id = ANY($3) AND NOT deleted AND NOT delivery_paused AND disconnected_since IS NULL AND coalesce(own_idle_sleep, idle_sleep) > 0
  AND CASE WHEN woke_for_inbox_at > greatest(activity_at, work_at)
    THEN greatest(woke_for_inbox_at, inbox_at) <= $1::timestamptz - make_interval(secs => $2)
    ELSE greatest(activity_at, work_at) <= $1::timestamptz - make_interval(secs => coalesce(own_idle_sleep, idle_sleep)) END`,
		s.now(), inboxIdle.Seconds(), awake)
	if err == nil {
		due, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	if err != nil {
		return fmt.Errorf("lifecycle: agents due a sleep check: %w", err)
	}
	for _, id := range awake {
		if !slices.Contains(due, id) && !s.opts.Link.CanUpdate(id) {
			continue
		}
		if _, err := s.SleepCheck(ctx, id); err != nil {
			s.log.Warn("lifecycle: sleep check", "agent_id", id, "error", err)
		}
	}
	return nil
}

// quiet reads what is due for an agent in whose sessions nothing goes on, its "sleep" or else an "update" of its daemon. The
// update waits for what its sessions ask.
func (s *Service) quiet(ctx context.Context, q projection.Querier, agentID string, asks bool) (due string, err error) {
	a, err := projection.ReadAgent(ctx, q, agentID)
	if err != nil || !a.Live() || a.Paused || a.StagedWake != nil {
		return "", err
	}
	last := a.ActivityAt
	if a.WorkAt.After(last) {
		last = a.WorkAt
	}
	since, idle := last, time.Duration(a.IdleSleep)*time.Second
	if a.WokeForInboxAt.After(since) {
		since, idle = a.WokeForInboxAt, inboxIdle
		if a.InboxAt.After(since) {
			since = a.InboxAt
		}
	}
	switch {
	case a.IdleSleep > 0 && s.now().Sub(since) >= idle:
		due = "sleep"
	case !asks && s.now().Sub(last) >= updateSettle && s.opts.Link.CanUpdate(agentID):
		due = "update"
	default:
		return "", nil
	}
	work, err := demands(ctx, q, `w.agent_id = $1 AND NOT w.answer ORDER BY w.agent_id, w.rank, w.seq`, agentID)
	if len(work) > 0 {
		due = ""
	}
	return due, err
}

// SleepCheck puts an agent to sleep that nothing keeps awake, or tells its daemon to update. Nobody waits while the daemon
// is asked for what holds the sandbox. All that it had to say before its answer is in the log then, and what is appended
// meanwhile moves the log's head: then neither happens.
func (s *Service) SleepCheck(ctx context.Context, agentID string) (slept bool, err error) {
	log := s.opts.Store.Log(agentID)
	head, err := log.Head(ctx)
	if err != nil {
		return false, err
	}
	busy, asks, err := projection.Busy(ctx, s.opts.Pool, agentID)
	if err != nil {
		return false, err
	}
	// The clocks come last: a turn that ends in between has moved them.
	due, err := s.quiet(ctx, s.opts.Pool, agentID, asks)
	if err != nil || due == "" {
		return false, err
	}
	hold := false
	if len(busy) == 0 {
		work, err := s.opts.Link.Work(ctx, agentID, time.Now().Add(s.opts.WorkDeadline))
		if err != nil || work == nil {
			return false, err
		}
		hold = work.GetHold()
	}
	if hold || len(busy) > 0 {
		if due == "update" {
			return false, nil
		}
		s.log.Info("lifecycle: agent busy; not sleeping", "agent_id", agentID, "hold", hold, "sessions", strings.Join(busy, ", "))
		return false, projection.RecordWork(ctx, s.opts.Pool, agentID, s.now())
	}
	err = log.Change(ctx, func(tx *eventstore.Tx) error {
		due, err := s.quiet(ctx, tx, agentID, asks)
		if err != nil || due == "" || tx.Head != head.Offset {
			return err
		}
		if due == "update" {
			s.log.Info("lifecycle: agent quiet; its daemon moves to the next release", "agent_id", agentID)
			s.opts.Link.Update(agentID)
			return nil
		}
		if err := projection.SetDeliveryPaused(ctx, tx, agentID, true); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, s.opts.WorkDeadline)
		defer cancel()
		if _, err := s.opts.Runtime.Sleep(ctx, &svcv1.SleepRequest{AgentId: agentID}); err != nil {
			return fmt.Errorf("lifecycle: runtime sleep: %w", err)
		}
		slept = true
		return nil
	})
	if err != nil || !slept {
		return false, err
	}
	s.log.Info("lifecycle: agent quiet; sleeping", "agent_id", agentID)
	return true, nil
}

// HangSweep has the sandbox of each hung daemon rebooted. After a gap between the sweeps every daemon has its whole
// threshold again, because the gateway may have been unable to hear it.
func (s *Service) HangSweep(ctx context.Context) error {
	last := s.swept
	s.swept = time.Time{}
	awake, err := s.awake(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	if now.Sub(last) > longestGap {
		s.watching = now
	}
	hung, err := s.opts.Link.Hung(ctx, awake, s.watching)
	if err != nil {
		return err
	}
	s.swept = now
	for _, h := range hung {
		s.log.Warn("lifecycle: daemon hung; rebooting its sandbox", "agent_id", h.AgentID, "reason", h.Reason, "since", h.Since)
		if _, err := s.opts.Runtime.Reboot(ctx, &svcv1.RebootRequest{AgentId: h.AgentID, Reason: "daemon_hung"}); err != nil {
			s.log.Warn("lifecycle: reboot request failed", "agent_id", h.AgentID, "error", err)
		}
	}
	return nil
}

var ErrInvalid = errors.New("lifecycle: invalid request")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

var ErrNotFound = errors.New("lifecycle: no such agent")

// change writes what the runtime tells of an agent. With fence the daemon that is connected is cut off, and has to say Hello.
func (s *Service) change(ctx context.Context, agentID string, do func(tx *eventstore.Tx) (fence bool, err error)) error {
	return s.opts.Store.Log(agentID).Change(ctx, func(tx *eventstore.Tx) error {
		if a, err := projection.ReadAgent(ctx, tx, agentID); err != nil || !a.Live() {
			return cmp.Or(err, ErrNotFound)
		}
		fence, err := do(tx)
		if err == nil && fence {
			err = tx.Raise(ctx)
		}
		return err
	})
}

// event is what the runtime tells, as an event of the log.
func event(agentID string, e *svcv1.SandboxEvent) (*corev1.Event, error) {
	out := &corev1.Event{Id: e.GetEventId(), Type: e.GetType(), AgentId: agentID, Actor: &corev1.Actor{Kind: "system"}, Cause: e.Cause,
		OccurredAt: e.GetOccurredAt(), Data: e.GetData()}
	by := e.GetRequester().GetActor()
	_, err := corejson.ParseTime(out.OccurredAt)
	switch {
	case !ids.Valid("evt", out.Id):
		return nil, invalid("event_id: want an evt_ id minted by the caller, got %q", out.Id)
	case corejson.EventType(out.Data) != out.Type:
		return nil, invalid("%s: the data does not match the type", out.Type)
	case err != nil:
		return nil, invalid("occurred_at: %v", err)
	case out.Type != "agent.sandbox.recreated" && e.Requester != nil:
		return nil, invalid("%s: only agent.sandbox.recreated has a requester", out.Type)
	case out.Type == "agent.sandbox.recreated" && by.GetKind() != "user" && by.GetKind() != "service":
		return nil, invalid("requester.actor: agent.sandbox.recreated wants a user or service actor, got %q", by.GetKind())
	case by != nil:
		out.Actor = by
	}
	return out, nil
}

// cuts are the events that the runtime appends, each with its reason, and for which of a turn's reasons it cuts off those
// that are open.
var cuts = map[string]string{
	"agent.sandbox.slept":                "",
	"agent.sandbox.recreated":            "",
	"agent.sandbox.lost":                 "sandbox_lost",
	"agent.sandbox.rebooted daemon_hung": "",
	"agent.sandbox.rebooted cold_boot":   "",
	"agent.sandbox.failed refused":       "",
	"agent.sandbox.failed daemon_hung":   "daemon_hung",
}

func (s *Service) AppendSandboxEvent(ctx context.Context, agentID string, se *svcv1.SandboxEvent) (int64, error) {
	e, err := event(agentID, se)
	if err != nil {
		return 0, err
	}
	what := strings.TrimSpace(e.Type + " " + e.Data.GetAgentSandboxRebooted().GetReason() + e.Data.GetAgentSandboxFailed().GetReason())
	interrupt, ok := cuts[what]
	if !ok {
		return 0, invalid("type: the runtime does not append %q", what)
	}
	if e.Type == "agent.sandbox.lost" {
		if err := s.opts.Store.Log(agentID).GiveUpCopy(ctx); err != nil {
			return 0, err
		}
	}
	err = s.change(ctx, agentID, func(tx *eventstore.Tx) (bool, error) {
		if known, err := tx.Repeated(ctx, e); err != nil || known {
			return false, err
		}
		events := []*corev1.Event{e}
		if interrupt != "" {
			open, err := projection.OpenMainTurns(ctx, tx, agentID)
			if err != nil {
				return false, err
			}
			for _, t := range open {
				events = append(events, cutOff(e, t, interrupt))
			}
		}
		return interrupt != "" || e.Type == "agent.sandbox.rebooted", tx.Append(ctx, events...)
	})
	if err != nil {
		return 0, err
	}
	s.log.Info("lifecycle: sandbox event appended", "agent_id", agentID, "type", e.Type, "event_id", e.Id, "seq", e.Seq)
	return e.Seq, nil
}

// cutOff ends a turn that the sandbox's own event cuts off: as stopped when a stop asked for its end.
func cutOff(cause *corev1.Event, t projection.OpenMainTurn, reason string) *corev1.Event {
	thread := projection.MainThread
	e := &corev1.Event{SessionId: &t.SessionID, ThreadId: &thread, TurnId: &t.TurnID, Cause: &cause.Id, OccurredAt: cause.OccurredAt}
	end := &corev1.SessionTurnEndedData{Outcome: "interrupted", Reason: &reason}
	if t.Stop != nil {
		end, e.Actor, e.Cause = &corev1.SessionTurnEndedData{Outcome: "stopped"}, t.Stop.Actor, &t.Stop.EventId
	}
	e.Data = &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: end}}
	return e
}

func (s *Service) StageWake(ctx context.Context, agentID string, se *svcv1.SandboxEvent) error {
	e, err := event(agentID, se)
	if err != nil {
		return err
	}
	if e.Type != "agent.sandbox.woke" && e.Type != "agent.sandbox.rolled_back" {
		return invalid("type: a wake stages agent.sandbox.woke or rolled_back, not %q", e.Type)
	}
	var staged bool
	if err := s.change(ctx, agentID, func(tx *eventstore.Tx) (bool, error) {
		staged, err = projection.StageWake(ctx, tx, e)
		return staged, err
	}); err != nil || !staged {
		return err
	}
	s.log.Info("lifecycle: wake staged", "agent_id", agentID, "type", e.Type, "event_id", e.Id)
	return nil
}

func (s *Service) SetInstanceIdleSleep(ctx context.Context, agentID string, seconds int32) error {
	if seconds < 0 {
		return invalid("idle_sleep_seconds: %d is negative", seconds)
	}
	return s.change(ctx, agentID, func(tx *eventstore.Tx) (bool, error) {
		return false, projection.SetInstanceIdleSleep(ctx, tx, agentID, seconds)
	})
}

func (s *Service) ResumeDelivery(ctx context.Context, agentID string) error {
	return s.change(ctx, agentID, func(tx *eventstore.Tx) (bool, error) {
		return true, projection.SetDeliveryPaused(ctx, tx, agentID, false)
	})
}
