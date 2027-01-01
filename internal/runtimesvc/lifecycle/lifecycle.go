// SPDX-License-Identifier: AGPL-3.0-only

// Package lifecycle keeps each agent's sandbox as it is wanted. A request changes what the record wants and nothing else
// (requests.go). The record says which step comes next, and when (Record.next). One operation at a time does the steps of a
// record (steps.go). What the gateway has to be told is stored with the fact itself, and told in a step of its own. So a
// step that failed, or whose process ended, is done again from its beginning, and nothing is lost or told twice.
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

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

const (
	leaseTime    = 2 * time.Minute
	callLimit    = 30 * time.Second
	tellEvery    = 5 * time.Second
	useTime      = 15 * time.Second
	backoffMin   = time.Minute
	backoffMax   = 10 * time.Minute
	keepEvery    = 10 * time.Minute
	rotateMargin = 5 * time.Minute
	rebootLimit  = 3
	rebootWindow = time.Hour
	alertAfter   = 3
)

// lossChecks are the times after the first "not found" at which the provider is asked again.
var lossChecks = []time.Duration{30 * time.Second, 150 * time.Second, 450 * time.Second}

type Timings struct {
	Step         time.Duration
	ForkCopy     time.Duration
	LeaseRenew   time.Duration
	FileWait     time.Duration
	FilePoll     time.Duration
	ServiceProbe time.Duration
}

type Options struct {
	Pool              *pgxpool.Pool
	Deployment        map[string]Instance
	Instances         []*svcv1.DeploymentInstance
	Open              func(kind, config string) (Opened, error)
	Check             func(ctx context.Context, kind, config string) error
	Gateway           svcv1.SandboxesClient
	Api               svcv1.ApiClient
	Env               string
	Sandboxes         SandboxServices
	Keys              signedtoken.Keys
	DaemonGatewayAddr string
	ModelEndpoint     string
	Now               func() time.Time
	Timings           Timings
	Logger            *slog.Logger
}

type Service struct {
	opts  Options
	t     Timings
	store store
	log   *slog.Logger

	ctx   context.Context
	close context.CancelFunc
	wg    sync.WaitGroup

	// asking is held for reading while an operation begins, so that SleepAll sees each one that began before it.
	asking   sync.RWMutex
	stopping context.Context
	sleepAll context.CancelFunc

	steps  map[step]func(ctx context.Context, r *Record) error
	dialed *connections
}

var (
	ErrLost     = errors.New("lifecycle: the sandbox is lost")
	ErrNotLost  = errors.New("lifecycle: the sandbox is not lost")
	ErrNotAwake = errors.New("lifecycle: the sandbox is not awake")
	ErrNotFound = errors.New("lifecycle: no such agent")
	ErrInvalid  = errors.New("lifecycle: invalid request")
	ErrFileWait = errors.New("lifecycle: the sandbox did not wake in time")
	ErrStopping = errors.New("lifecycle: the runtime is stopping")
	ErrBusy     = errors.New("lifecycle: another operation holds the sandbox")
	errTaken    = errors.New("lifecycle: another operation has the record")
	errDeleted  = errors.New("lifecycle: the agent was deleted")
)

func New(opts Options) (*Service, error) {
	if opts.Pool == nil || opts.Open == nil || opts.Check == nil || opts.Gateway == nil || opts.Api == nil ||
		opts.Keys.Empty() {
		return nil, errors.New("lifecycle: Pool, Open, Check, Gateway, Api and Keys are required")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Service{opts: opts, log: opts.Logger, t: Timings{
		Step:         cmp.Or(opts.Timings.Step, 5*time.Minute),
		ForkCopy:     cmp.Or(opts.Timings.ForkCopy, 2*time.Hour),
		LeaseRenew:   cmp.Or(opts.Timings.LeaseRenew, 30*time.Second),
		FileWait:     cmp.Or(opts.Timings.FileWait, 30*time.Second),
		FilePoll:     cmp.Or(opts.Timings.FilePoll, 250*time.Millisecond),
		ServiceProbe: cmp.Or(opts.Timings.ServiceProbe, 5*time.Second),
	}}
	s.store = store{pool: opts.Pool, now: s.now}
	s.ctx, s.close = context.WithCancel(context.Background())
	s.stopping, s.sleepAll = context.WithCancel(s.ctx)
	s.steps = map[step]func(context.Context, *Record) error{
		tell: s.tell, destroy: s.destroy, replace: s.replace, copying: s.copy, unfork: s.unfork,
		look: s.look, stop: s.stop, examine: s.examine, keep: s.keep, start: s.start,
	}
	if opts.Sandboxes == nil {
		s.dialed = &connections{s: s, open: map[string]*grpc.ClientConn{}}
		s.opts.Sandboxes = s.dialed
	}
	return s, nil
}

func (s *Service) Close() {
	s.asking.Lock()
	s.close()
	s.asking.Unlock()
	s.wg.Wait()
	if s.dialed != nil {
		s.dialed.close("")
	}
}

func (s *Service) Wait() { s.wg.Wait() }

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

func (s *Service) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick begins what is due, and takes over the operations whose process is gone.
func (s *Service) Tick(ctx context.Context) {
	due, err := s.readable(ctx, `WHERE due_at <= $1 ORDER BY due_at LIMIT 500`, s.now())
	if err != nil {
		s.log.Warn("lifecycle: due records", "error", err)
		return
	}
	for _, r := range due {
		s.begin(ctx, r.AgentID)
	}
	s.handRuns(ctx)
}

func (s *Service) begin(ctx context.Context, agentID string) {
	if err := s.ask(ctx, agentID, func(*Record) error { return nil }); err != nil {
		s.log.Warn("lifecycle: begin what is due", "agent_id", agentID, "error", err)
	}
}

// ask changes what is wanted of a sandbox. A step that is due then begins at once; when an operation works on the
// record, it goes on with it. A change that returns errUnchanged writes and begins nothing.
func (s *Service) ask(ctx context.Context, agentID string, change func(r *Record) error) error {
	s.asking.RLock()
	defer s.asking.RUnlock()
	r, begun, err := s.take(ctx, agentID, "", func(r, _ *Record) error { return change(r) })
	if begun {
		s.wg.Go(func() { s.work(r) })
	}
	return err
}

// request is an ask that a server which stops turns away.
func (s *Service) request(ctx context.Context, agentID string, change func(r *Record) error) error {
	if s.stopping.Err() != nil {
		return ErrStopping
	}
	return s.ask(ctx, agentID, change)
}

// take changes a record, and says whether the caller now has it to do the step that is due.
func (s *Service) take(ctx context.Context, agentID, other string,
	change func(r, other *Record) error) (r *Record, begun bool, err error) {
	r, err = s.store.update(ctx, agentID, other, func(r, other *Record) error {
		if err := change(r, other); err != nil || s.busy(r) {
			return err
		}
		r.Op, r.Again = nil, false
		if begun = s.due(r); begun {
			r.Op = &op{ID: ids.New("op"), Until: s.now().Add(leaseTime)}
		}
		return nil
	})
	return r, begun && err == nil, err
}

func (s *Service) busy(r *Record) bool { return r.LentTo != "" || s.working(r) }

func (s *Service) working(r *Record) bool { return r.Op != nil && r.Op.Until.After(s.now()) }

func (s *Service) idle(r *Record) (bool, error) { return r == nil || !s.working(r), nil }

// due says whether a step is due now. While the server stops, only those begin that end something.
func (s *Service) due(r *Record) bool {
	st, at := r.next()
	ends := slices.Contains([]step{tell, stop, destroy, unfork}, st)
	return st != none && !at.After(s.now()) && (ends || s.stopping.Err() == nil) && s.ctx.Err() == nil
}

// await reads a record until done says so, or fails. While the server stops, a read that fails is tried again.
func (s *Service) await(ctx context.Context, agentID string, done func(r *Record) (bool, error)) error {
	for {
		r, err := s.store.get(ctx, agentID)
		if err != nil && s.stopping.Err() == nil {
			return err
		}
		if err == nil {
			if ok, err := done(r); ok || err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(s.t.FilePoll):
		}
	}
}

// work does the steps of a record until none is due. When the agent is deleted meanwhile, the next one is that.
func (s *Service) work(r *Record) {
	for r.Op != nil && s.ctx.Err() == nil {
		st, _ := r.next()
		err := s.do(st, r)
		if err == nil || r.Deleted && st != destroy {
			continue
		}
		if !errors.Is(err, errTaken) && s.ctx.Err() == nil {
			err = s.failed(st, r, err)
		}
		if err != nil && (st == destroy || !r.Deleted) {
			if s.ctx.Err() == nil {
				s.log.Warn("lifecycle: an operation ended early", "agent_id", r.AgentID, "step", st, "error", err)
			}
			return
		}
	}
}

func (s *Service) do(st step, r *Record) error {
	limit := s.t.Step
	switch st {
	case tell:
		limit = callLimit
	case copying:
		limit = s.t.ForkCopy
	}
	ctx, closeProviders := withProviders(s.ctx)
	defer closeProviders()
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	held := *r
	return within(ctx, limit, func(ctx context.Context) error {
		s.wg.Go(func() { s.holdLease(ctx, end, st, held) })
		return s.steps[st](ctx, r)
	})
}

// within limits a step, or a part of one. The error of one that was ended says why.
func within(ctx context.Context, limit time.Duration, f func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeoutCause(ctx, limit, fmt.Errorf("it took longer than %s", limit))
	defer cancel()
	err := f(ctx)
	if until, _ := ctx.Deadline(); !until.After(time.Now()) {
		<-ctx.Done()
	}
	if why := context.Cause(ctx); err != nil && why != nil && !errors.Is(err, why) {
		return fmt.Errorf("%w: %w", why, err)
	}
	return err
}

// holdLease keeps the record while a step runs, and ends the step when the record is somebody else's, or when the agent
// is deleted or the source of its copy.
func (s *Service) holdLease(ctx context.Context, end context.CancelCauseFunc, st step, held Record) {
	until := held.Op.Until
	t := time.NewTicker(s.t.LeaseRenew)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-time.After(until.Sub(s.now())):
		}
		limit := min(callLimit, until.Sub(s.now()))
		if limit <= 0 {
			limit = time.Second // to see whether another process has it by now
		}
		err := within(ctx, limit, func(ctx context.Context) error {
			r, err := s.store.update(ctx, held.AgentID, "", func(r, _ *Record) error {
				switch {
				case r.Op == nil || r.Op.ID != held.Op.ID:
					return errTaken
				case r.Deleted && st != destroy:
					return errDeleted
				}
				r.Op.Until = s.now().Add(leaseTime)
				return nil
			})
			if err == nil {
				until = r.Op.Until
			}
			if err == nil && st == copying {
				_, err = s.lent(ctx, &held)
			}
			return err
		})
		if err != nil && !until.After(s.now()) {
			err = fmt.Errorf("%w: %w", errTaken, err)
		}
		if errors.Is(err, errTaken) || errors.Is(err, errDeleted) || errors.Is(err, errSourceGone) {
			end(err)
			return
		}
		if err != nil && ctx.Err() == nil {
			s.log.Warn("lifecycle: renew a lease", "agent_id", held.AgentID, "error", err)
		}
	}
}

// save writes what a step found out on its way. It fails when the operation has lost the record, and when the agent was
// deleted, which r says then.
func (s *Service) save(r *Record, change func(r *Record)) error {
	return s.saveBoth(r, "", func(r, _ *Record) { change(r) })
}

func (s *Service) saveBoth(r *Record, other string, change func(r, other *Record)) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), callLimit)
	defer cancel()
	now, err := s.store.update(ctx, r.AgentID, other, func(now, other *Record) error {
		switch {
		case now.Op == nil || now.Op.ID != r.Op.ID:
			return errTaken
		case now.Deleted && !r.Deleted:
			*r = *now
			return errDeleted
		}
		now.Op.Until = s.now().Add(leaseTime)
		change(now, other)
		return nil
	})
	if err == nil {
		*r = *now
	}
	return err
}

// done is the save that ends a step. The operation goes on with the next one when that is due; the upkeep of a sandbox
// that runs is left to the next tick.
func (s *Service) done(r *Record, change func(r *Record)) error {
	return s.doneBoth(r, "", func(r, _ *Record) { change(r) })
}

func (s *Service) doneBoth(r *Record, other string, change func(r, other *Record)) error {
	return s.saveBoth(r, other, func(r, other *Record) {
		change(r, other)
		r.Again = false
		if st, _ := r.next(); st == keep || !s.due(r) {
			r.Op = nil
		}
	})
}

func backoff(failures int) time.Duration {
	return min(backoffMin<<min(max(failures, 1)-1, 8), backoffMax)
}

// failed writes down that a step failed, and with it what comes next.
func (s *Service) failed(st step, r *Record, cause error) error {
	reason, message, alert := printable(sandbox.Reason(cause)), printable(cause.Error()), false
	if st == destroy && reason != "" {
		message = "cleanup requires a change: " + message
	}
	err := s.done(r, func(r *Record) {
		now := s.now()
		switch {
		case st == tell:
			r.TellAt = now.Add(tellEvery)
			return
		case st == copying:
			r.Fork.Problem, r.At = message, now
			return
		case r.Again && st != stop:
			r.At = now
			return
		case errors.Is(cause, sandbox.ErrNotFound) && r.SandboxID != "" && r.Missing == nil &&
			slices.Contains([]step{stop, examine, keep, start}, st):
			r.Missing, r.At = &missing{Since: now}, now.Add(lossChecks[0])
			return
		case st == look, st == stop && !r.Awake:
			r.At, alert = now.Add(lossChecks[0]), st == stop
			return
		case st == stop && r.Held == "":
			r.Stopping, r.Wake, r.At = false, nil, now
			r.Tell = append(r.Tell, owed{Deliver: true})
			return
		}
		r.Failures++
		r.At = now.Add(backoff(r.Failures))
		rebooting := r.Awake && (r.Hung || r.FromDisk)
		alert = reason != "" || st == stop || r.Failures >= alertAfter && !rebooting
		switch st {
		case replace:
			r.Recreate, r.Blocked, r.Problem = nil, reason != "", cmp.Or(reason, message)
		case destroy:
			r.Blocked, r.Problem = reason != "", message
		case examine, start:
			r.Blocked, r.Problem = reason != "", reason
			if r.Blocked && rebooting {
				r.stopHung(now, reason)
			} else if r.halfStarted() {
				r.At = now
			}
		}
	})
	if err != nil {
		return err
	}
	level := slog.LevelWarn
	if alert {
		level = slog.LevelError
	}
	s.log.Log(s.ctx, level, "lifecycle: "+string(st)+" failed", "agent_id", r.AgentID, "sandbox_provider", r.Provider,
		"sandbox_id", r.SandboxID, "failures", r.Failures, "blocked", r.Blocked, "missing", r.Missing != nil,
		"retry_at", r.At, "alert", alert, "error", message)
	return nil
}

// printable is a text that Postgres stores and an event carries.
func printable(text string) string {
	return strings.ToValidUTF8(strings.ReplaceAll(text, "\x00", ""), "\uFFFD")
}

// tell tells the gateway what it is owed. It takes an event once and stages no wake that a daemon has taken, so all of it
// may be told again.
func (s *Service) tell(ctx context.Context, r *Record) error {
	if err := s.say(ctx, r); err != nil {
		return err
	}
	return s.done(r, (*Record).told)
}

func (s *Service) say(ctx context.Context, r *Record) error {
	gw := s.opts.Gateway
	for _, t := range r.Tell {
		var err error
		e := t.Event.SandboxEvent
		switch data := e.GetData(); {
		case t.EndFork != "":
			_, err = gw.EndFork(ctx, &svcv1.EndForkRequest{AgentId: r.AgentID, OpId: t.EndFork})
		case t.Deliver:
			_, err = gw.ResumeDelivery(ctx, &svcv1.ResumeDeliveryRequest{AgentId: r.AgentID})
		case data.GetAgentSandboxWoke() != nil, data.GetAgentSandboxRolledBack() != nil:
			_, err = gw.StageWake(ctx, &svcv1.StageWakeRequest{AgentId: r.AgentID, Event: e})
		default:
			_, err = gw.AppendSandboxEvent(ctx, &svcv1.AppendSandboxEventRequest{AgentId: r.AgentID, Event: e})
		}
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		s.log.Info("lifecycle: told the gateway", "agent_id", r.AgentID, "sandbox_id", r.SandboxID,
			"event", e.GetType(), "end_fork", t.EndFork, "deliver", t.Deliver, "unknown", err != nil)
	}
	return nil
}

// told takes away what the gateway has been told.
func (r *Record) told() {
	for _, t := range r.Tell {
		r.State = cmp.Or(t.State, r.State)
	}
	r.Tell, r.TellAt = nil, time.Time{}
}

// owe notes an event that the gateway has to be told, and the agent's state from then on, if it changes.
func (r *Record) owe(e event, state string) { r.Tell = append(r.Tell, owed{Event: e, State: state}) }

func (s *Service) event(data proto.Message) event {
	d := corejson.EventData(data)
	return event{&svcv1.SandboxEvent{EventId: ids.New("evt"), Type: corejson.EventType(d), Data: d,
		OccurredAt: corejson.FormatTime(s.now())}}
}
