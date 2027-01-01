// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

const (
	TriggerMessage  = "message"
	TriggerInbox    = "inbox"
	TriggerCommit   = "commit"
	TriggerFile     = "file"
	TriggerExec     = "exec"
	TriggerPty      = "pty"
	TriggerFork     = "fork"
	triggerRecreate = "recreate"
)

func (s *Service) Wake(ctx context.Context, agentID, trigger, cause string) error {
	return s.askWake(ctx, agentID, trigger, cause, false)
}

// askWake asks for a sandbox that runs. A retry, which the gateway's sweep sends for work that still waits, leaves a
// sandbox as it is that was refused or needs a change. Anybody else has it tried again; a caller who waits for it himself
// only once the backoff is over. While the server stops, work is noted for the next one.
func (s *Service) askWake(ctx context.Context, agentID, trigger, cause string, retry bool) error {
	ask, work := s.ask, slices.Contains([]string{TriggerMessage, TriggerInbox, TriggerCommit}, trigger)
	if !work {
		ask = s.request
		if !slices.Contains([]string{TriggerFile, TriggerExec, TriggerPty}, trigger) {
			return fmt.Errorf("%w: trigger %q", ErrInvalid, trigger)
		}
	}
	return ask(ctx, agentID, func(r *Record) error {
		if err := r.exists(); err != nil {
			return err
		}
		sleeps := !r.Awake || r.Stopping || r.LentTo != ""
		if retry && (r.Blocked || r.Held != "") || !sleeps && !r.Blocked {
			return errUnchanged
		}
		if sleeps && (r.Wake == nil || r.Blocked) {
			r.Wake = &wake{Trigger: trigger, Cause: cause}
		}
		later := r.halfStarted() || r.Failures > 0 && r.At.After(s.now())
		if r.Stopping || later && !work {
			return nil
		}
		r.Again = r.Again || s.busy(r) && work && !retry
		r.Blocked, r.Held = false, ""
		if !later && r.Missing == nil {
			r.At = s.now()
		}
		s.log.Info("lifecycle: wake asked", "agent_id", agentID, "trigger", trigger)
		return nil
	})
}

// Sleep puts a sandbox to sleep, unless somebody is about to use it.
func (s *Service) Sleep(ctx context.Context, agentID string) error {
	return s.request(ctx, agentID, func(r *Record) error {
		if r.UsedUntil.After(s.now()) {
			return fmt.Errorf("%w: somebody works in it", ErrNotAwake)
		}
		if err := r.exists(); err != nil {
			return err
		}
		if !r.Awake || r.Stopping || s.busy(r) {
			return ErrNotAwake
		}
		r.rest(s.now())
		return nil
	})
}

// rest has a sandbox paused. One that is not awake yet stays wanted.
func (r *Record) rest(now time.Time) {
	if r.Awake && !r.Stopping {
		r.Wake, r.Failures = nil, 0
	}
	r.Stopping, r.At = true, now
}

// SleepAll puts every sandbox to sleep, for a server that stops: it lets the operations end that run, then pauses what
// still runs. It returns how many sleep.
func (s *Service) SleepAll(ctx context.Context) (int, error) {
	s.asking.Lock()
	s.sleepAll()
	s.asking.Unlock()
	all, err := s.store.list(ctx, `WHERE record ?| '{awake,runs,op}' AND NOT record ? 'deleted'`)
	for _, r := range all {
		if e := s.await(ctx, r.AgentID, s.idle); e != nil {
			err = errors.Join(err, fmt.Errorf("agent %s: %w", r.AgentID, e))
		}
	}
	for _, r := range all {
		err = errors.Join(err, s.ask(ctx, r.AgentID, func(r *Record) error {
			if (r.Awake || r.Runs) && r.exists() == nil && !s.busy(r) {
				r.rest(s.now())
			}
			return nil
		}))
	}
	slept, left := 0, []string(nil)
	for _, r := range all {
		err = errors.Join(err, s.await(ctx, r.AgentID, func(r *Record) (bool, error) {
			switch {
			case r != nil && s.working(r):
				return false, nil
			case r == nil || r.Deleted || r.Lost:
			case r.Awake || r.Runs:
				left = append(left, r.AgentID+" "+cmp.Or(r.State, Sleeping))
			default:
				slept++
			}
			return true, nil
		}))
	}
	if len(left) > 0 {
		s.log.Warn("lifecycle: the runtime stops with sandboxes that were not put to sleep", "count", len(left), "left", left)
	}
	return slept, err
}

// Reboot is asked for a daemon that hangs. After three reboots in an hour its sandbox is paused instead.
func (s *Service) Reboot(ctx context.Context, agentID, reason string) error {
	if reason != "daemon_hung" {
		return fmt.Errorf("%w: reason %q", ErrInvalid, reason)
	}
	return s.request(ctx, agentID, func(r *Record) error {
		if err := r.exists(); err != nil {
			return err
		}
		switch {
		case r.Awake && (r.Hung || r.FromDisk || !r.Ready && !s.busy(r)):
			return errUnchanged
		case !r.ready() || s.busy(r):
			return ErrNotAwake
		}
		now := s.now()
		if n := len(s.recentReboots(r)); n >= rebootLimit {
			r.stopHung(now, fmt.Sprintf("the daemon stayed hung after %d reboots within %s", n, rebootWindow))
			s.log.Error("lifecycle: the daemon is still hung after the reboot limit; stopping its sandbox", "agent_id", agentID,
				"reboots", n, "window", rebootWindow.String(), "alert", true)
			return nil
		}
		r.Hung, r.Ready, r.At, r.Failures = true, false, now, 0
		return nil
	})
}

func (s *Service) recentReboots(r *Record) []time.Time {
	return slices.DeleteFunc(slices.Clone(r.Reboots), func(t time.Time) bool { return s.now().Sub(t) >= rebootWindow })
}

// stopHung gives a sandbox up whose daemon hangs: it is paused, and stays so until somebody asks for it again.
func (r *Record) stopHung(now time.Time, message string) {
	r.Stopping, r.Held, r.Problem, r.At, r.Failures = true, HeldDaemonHung, message, now, 0
	r.Wake, r.Hung, r.FromDisk, r.Blocked = nil, false, false, false
}

// RecreateSandbox replaces a lost sandbox, and returns once the new one has been started. It goes on when the caller goes
// away. A request that is repeated joins the first.
func (s *Service) RecreateSandbox(ctx context.Context, agentID, eventID string, requester *svcv1.Requester) error {
	if !ids.Valid("evt", eventID) {
		return fmt.Errorf("%w: event_id %q", ErrInvalid, eventID)
	}
	if t := requester.GetActor().GetKind(); t != "user" && t != "service" {
		return fmt.Errorf("%w: requester actor %q", ErrInvalid, t)
	}
	if err := s.request(ctx, agentID, func(r *Record) error {
		switch {
		case r.Deleted:
			return ErrNotFound
		case r.Recreated == eventID, r.Recreate != nil && r.Recreate.EventId == eventID:
			return errUnchanged
		case !r.Lost:
			return ErrNotLost
		case s.busy(r):
			return fmt.Errorf("%w: another operation runs", ErrNotAwake)
		}
		e := s.event(&corev1.AgentSandboxRecreatedData{})
		e.EventId, e.Requester = eventID, requester
		r.Recreate, r.At, r.Failures, r.Blocked, r.Held, r.Problem = &e, s.now(), 0, false, "", ""
		return nil
	}); err != nil {
		return err
	}
	return s.await(ctx, agentID, func(r *Record) (bool, error) {
		switch {
		case r == nil, r.Deleted:
			return false, ErrNotFound
		case s.busy(r), r.Recreate != nil && s.stopping.Err() == nil:
			return false, nil
		case r.Recreate != nil:
			return false, ErrStopping
		case r.Recreated == eventID:
			return r.Lost || r.State != Lost, nil
		case r.Held == HeldRefused:
			return false, &RunRefusedError{Reason: r.Problem}
		case r.Blocked:
			return false, &sandbox.Refused{Reason: r.Problem}
		}
		return false, errors.New(r.Problem)
	})
}

func (s *Service) DeleteSandbox(ctx context.Context, agentID string) error {
	return s.ask(ctx, agentID, func(r *Record) error {
		if r.Deleted {
			return errUnchanged
		}
		r.Deleted, r.LentTo, r.Recreate, r.Tell = true, "", nil, nil
		r.deleteAgain(s.now())
		return nil
	})
}

func (r *Record) deleteAgain(now time.Time) {
	r.At, r.Failures, r.Blocked, r.Problem, r.Again = now, 0, false, "", true
}

// SetSecrets has the agent's secrets written into a sandbox that runs, and paddock's credentials with them.
func (s *Service) SetSecrets(ctx context.Context, agentID string) error {
	return s.ask(ctx, agentID, func(r *Record) error {
		if !r.Runs || r.Deleted {
			return errUnchanged
		}
		if r.RenewAt, r.Again = s.now(), true; r.Awake && r.Ready && r.Missing == nil {
			r.At = r.RenewAt
		}
		return nil
	})
}

// probe looks at once at a sandbox that does not answer.
func (s *Service) probe(agentID, silent string) {
	err := s.ask(s.ctx, agentID, func(r *Record) error {
		if !r.ready() || s.busy(r) {
			return errUnchanged
		}
		s.log.Warn("lifecycle: no answer from the sandbox; checking it", "agent_id", agentID, "silent", silent)
		r.At = s.now()
		return nil
	})
	if err != nil && s.ctx.Err() == nil {
		s.log.Warn("lifecycle: probe", "agent_id", agentID, "error", err)
	}
}

func (s *Service) configHosts() HostSet {
	return HostSet{GatewayAddr: s.opts.DaemonGatewayAddr, ModelEndpoint: s.opts.ModelEndpoint}
}

type credentialHost struct{ audience, host string }

func credentialHosts(h HostSet) []credentialHost {
	models, gateway := "", h.GatewayAddr
	if u, err := url.Parse(h.ModelEndpoint); err == nil {
		models = u.Hostname()
	}
	if host, _, err := net.SplitHostPort(gateway); err == nil {
		gateway = host
	}
	return []credentialHost{{signedtoken.AudienceGateway, gateway}, {signedtoken.AudienceModels, models}}
}

func (s *Service) ReservedHosts() []string {
	var hosts []string
	for _, c := range credentialHosts(s.configHosts()) {
		if c.host != "" && !slices.Contains(hosts, c.host) {
			hosts = append(hosts, c.host)
		}
	}
	return hosts
}

// SandboxWelcome is what the daemon is told of its sandbox: the model endpoint it woke with, and how often it was resumed.
// Without it the gateway accepts no Hello, so a daemon gets no work before it has the files of its run.
func (s *Service) SandboxWelcome(ctx context.Context, agentID string) (string, int64, error) {
	r, err := s.store.get(ctx, agentID)
	if err != nil {
		return "", 0, err
	}
	if r != nil && r.Stale {
		return "", 0, status.Error(codes.Unavailable, "lifecycle: the sandbox's files are not written yet")
	}
	if r == nil || r.Hosts == (HostSet{}) {
		return s.opts.ModelEndpoint, 0, nil
	}
	return r.Hosts.ModelEndpoint, r.Resumes, nil
}

func (s *Service) Record(ctx context.Context, agentID string) (*Record, error) {
	return s.store.get(ctx, agentID)
}

// ProviderChanged is told of a changed configuration. The next step reads it; the deletes that wait are tried again.
func (s *Service) ProviderChanged(ctx context.Context, provider string) error {
	if !projectInstance(provider) {
		return fmt.Errorf("%w: sandbox_provider %q", ErrInvalid, provider)
	}
	return s.retryDeletes(ctx, `record ->> 'provider' = $1`, provider)
}

func (s *Service) retryDeletes(ctx context.Context, which string, args ...any) error {
	recs, err := s.readable(ctx, `WHERE record ? 'deleted' AND `+which, args...)
	for _, r := range recs {
		err = errors.Join(err, s.ask(ctx, r.AgentID, func(r *Record) error {
			if !r.Deleted {
				return errUnchanged
			}
			r.deleteAgain(s.now())
			return nil
		}))
	}
	return err
}
