// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"cmp"
	"context"
	"encoding/json"
	"time"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// The states of a View that a client sees as awake, sleeping or none.
const (
	Waking    = "waking"
	Pausing   = "pausing"
	Rebooting = "rebooting"
	Deleting  = "deleting"
)

type ResumeError struct{ Reason string }

type RebootAt struct{ At time.Time }

// View is a record as the tests ask for it: what it does now in one word, and what it waits for.
type View struct {
	AgentID, SandboxID, State, Provider, ProviderKind string
	OpID, WakeTrigger, WakeCause, Held                string
	WakeError, LastWakeError, DeleteError             string
	ClaimToken, ForkSource, ForkOp, ForkPhase         string
	ResumeDelivery                                    string
	Lost, PendingWake, ResumeOwed, PauseOwed          bool
	FinishRecreate, RestartDaemon                     bool
	Failures, MissingChecks, Owed                     int
	WakeNumber, Resumes                               int64
	RetryAt, MissingSince, CheckAt, KeepaliveAt       time.Time
	RenewAt, StartedAt, RunStartedAt, ForkRunAt       time.Time
	Pauses                                            map[int64]time.Time
	Reboots                                           []RebootAt
	ResumeError                                       *ResumeError
	Hosts                                             HostSet
	IdleSleep                                         *time.Duration
}

func view(r *Record) *View {
	st, _ := r.next()
	v := &View{AgentID: r.AgentID, SandboxID: r.SandboxID, State: Sleeping, Provider: r.Provider, ProviderKind: r.Kind,
		Held: r.Held, ClaimToken: r.Claim, Lost: r.Lost, PendingWake: r.Awake && r.Stopping && r.Wake != nil,
		ResumeOwed: r.Awake && !r.Ready && !r.Hung && !r.FromDisk, PauseOwed: r.halfStarted(), RestartDaemon: r.RestartDaemon,
		Failures: r.Failures, Owed: len(r.Tell), WakeNumber: r.WakeNumber, Resumes: r.Resumes, RenewAt: r.RenewAt, StartedAt: r.StartedAt,
		Pauses: r.Pauses, Hosts: r.Hosts, IdleSleep: r.IdleSleep}
	for _, t := range r.Reboots {
		v.Reboots = append(v.Reboots, RebootAt{At: t})
	}
	for _, t := range r.Tell {
		if t.Deliver {
			v.ResumeDelivery = "owed"
		}
	}
	if r.Op != nil {
		v.OpID = r.Op.ID
	} else if r.LentTo != "" {
		v.OpID = "lent to " + r.LentTo
	}
	if r.Fork != nil {
		v.ForkSource, v.ForkOp, v.ForkPhase = r.Fork.Source, r.Fork.Op, "claimed"
		if r.Fork.Begun {
			v.ForkPhase = "running"
		}
	}
	if r.Wake != nil {
		if v.FinishRecreate = r.Wake.Trigger == triggerRecreate; !v.FinishRecreate {
			v.WakeTrigger, v.WakeCause = r.Wake.Trigger, r.Wake.Cause
		}
	}
	if v.RunStartedAt = r.Run.Since; !r.Awake {
		v.ForkRunAt = r.Run.Since
	}
	if r.Missing != nil {
		v.MissingSince, v.MissingChecks, v.CheckAt = r.Missing.Since, r.Missing.Checks, r.At
	}
	switch {
	case r.Deleted:
		v.State, v.DeleteError = Deleting, r.Problem
	case r.Awake && r.Stopping:
		v.State = Pausing
	case r.Awake && (r.Hung || r.FromDisk):
		v.State = Rebooting
	case r.Awake:
		v.State, v.KeepaliveAt = Awake, r.At
		if r.Blocked {
			v.ResumeError = &ResumeError{Reason: r.Problem}
		}
	case r.halfStarted(), st == start && r.Op != nil:
		v.State = Waking
	}
	if !r.Awake && !r.Lost {
		if r.Blocked || r.Held != "" {
			v.WakeError = r.Problem
		}
		if r.Failures > 0 && !r.Deleted {
			v.LastWakeError = cmp.Or(r.Problem, "the sandbox did not wake")
		}
	}
	if waits := r.Deleted && !r.Blocked || v.State == Pausing || v.State == Rebooting || v.State != Awake && r.Wake != nil; waits {
		v.RetryAt = r.At
	}
	return v
}

func (s *Service) View(ctx context.Context, agentID string) (*View, error) {
	r, err := s.store.get(ctx, agentID)
	if err != nil || r == nil {
		return nil, err
	}
	return view(r), nil
}

func (s *Service) SandboxStates(ctx context.Context, agentIDs []string) (map[string]string, error) {
	res, err := server{s: s}.GetSandboxStates(ctx, &svcv1.GetSandboxStatesRequest{AgentIds: agentIDs})
	return res.GetStates(), err
}

func (s *Service) Due(ctx context.Context, now time.Time) ([]string, error) {
	due, err := s.store.list(ctx, `WHERE due_at <= $1`, now)
	var out []string
	for _, r := range due {
		out = append(out, r.AgentID)
	}
	return out, err
}

// Waits is when the next step is due, apart from the upkeep of a sandbox that runs well with the credentials and secrets that
// it should have.
func (s *Service) Waits(ctx context.Context) (at time.Time, waits bool, err error) {
	recs, err := s.store.list(ctx, `WHERE due_at IS NOT NULL ORDER BY due_at`)
	for _, r := range recs {
		st, due := r.next()
		if r.Op != nil {
			return r.Op.Until, true, err
		}
		if st != keep || r.Failures > 0 || len(r.Tell) > 0 || !r.RenewAt.After(s.now()) {
			return due, true, err
		}
	}
	return time.Time{}, false, err
}

// Set puts facts into the record as they are stored; nil takes one away.
func (s *Service) Set(ctx context.Context, agentID string, facts map[string]any) error {
	doc, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	_, err = s.store.update(ctx, agentID, "", func(r, _ *Record) error { return json.Unmarshal(doc, r) })
	return err
}

// HoldLease holds a lease that ends then, and returns once the step has to end.
func (s *Service) HoldLease(ctx context.Context, agentID string, until time.Time) error {
	ctx, end := context.WithCancelCause(ctx)
	s.holdLease(ctx, end, start, Record{AgentID: agentID, Op: &op{ID: "op_1", Until: until}})
	return context.Cause(ctx)
}
