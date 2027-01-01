// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

// start makes the sandbox run: a new one, one that sleeps, one that the provider paused, one whose daemon hung. All of
// them end in the same way, with the files written, the supervisor running and the event that tells it.
func (s *Service) start(ctx context.Context, r *Record) error {
	created, anew := r.SandboxID == "", r.FromDisk
	if !r.Awake && !r.Runs {
		if reason := s.refusal(ctx, r); reason != "" {
			return s.refused(r, reason)
		}
	}
	if r.SandboxID == "" {
		if err := s.create(ctx, r); err != nil {
			return err
		}
	}
	p, err := s.provider(ctx, r)
	if err = cmp.Or(err, ctx.Err()); err != nil {
		return err
	}
	if err := s.save(r, func(r *Record) {
		if !r.Runs && !created {
			r.Resumes++
		}
		r.Runs, r.Stale = true, true
		if h := s.configHosts(); !r.Awake && r.Hosts != h {
			r.Hosts, r.RestartDaemon = h, r.Hosts != (HostSet{})
		}
	}); err != nil {
		return err
	}
	if anew {
		if err := p.Reboot(ctx, r.SandboxID); err != nil {
			return fmt.Errorf("reboot: %w", err)
		}
	}
	number := r.WakeNumber
	if !r.Awake {
		number++
	}
	id := fmt.Sprintf("%d.%d", number, r.StartedAt.UnixMilli())
	var idle *time.Duration
	up, out, err := s.enter(ctx, p, r, daemonrelease.SuperviseScript(paddockd, number, id, r.RestartDaemon), func() (err error) {
		idle, err = s.giveIdleSleep(ctx, p, r, !r.Awake)
		return err
	})
	if err != nil {
		return err
	}
	var found int64
	if m := wakeLine.FindStringSubmatch(out); m != nil {
		if found, err = strconv.ParseInt(m[1], 10, 64); err != nil {
			return err
		}
	}
	return s.done(r, func(r *Record) {
		now := s.now()
		switch {
		case found > 0 && found < r.WakeNumber:
			r.owe(s.rolledBack(r, found), Awake)
		case r.Awake:
		case r.Wake.Trigger == triggerRecreate:
			r.State = Awake
		default:
			e := s.event(&corev1.AgentSandboxWokeData{Trigger: r.Wake.Trigger})
			if r.Wake.Cause != "" {
				e.Cause = &r.Wake.Cause
			}
			r.owe(e, Awake)
		}
		r.Awake, r.Ready, r.Stale, r.FromDisk, r.RestartDaemon, r.Wake, r.WakeNumber = true, true, false, false, false, nil, number
		r.At, r.StartedAt, r.Failures, r.Blocked, r.Problem, r.Held, r.IdleSleep = now, now, 0, false, "", "", idle
		r.renewed(now)
		r.size(up.VCPUs, up.MemoryGiB)
		s.log.Info("lifecycle: started", "agent_id", r.AgentID, "sandbox_id", r.SandboxID, "wake_number", number)
	})
}

// examine tells a daemon that hangs from one whose sandbox the provider paused, which only has to be resumed.
func (s *Service) examine(ctx context.Context, r *Record) error {
	p, err := s.provider(ctx, r)
	if err != nil {
		return err
	}
	sb, err := p.KeepAlive(ctx, r.SandboxID)
	if err != nil {
		return err
	}
	return s.done(r, func(r *Record) {
		r.Hung, r.At, r.Failures = false, s.now(), 0
		if sb.State == sandbox.StatePaused {
			r.Runs = false
			return
		}
		s.log.Warn("lifecycle: rebooting a hung daemon's sandbox", "agent_id", r.AgentID, "sandbox_id", r.SandboxID)
		r.FromDisk, r.Reboots = true, append(s.recentReboots(r), s.now())
		r.owe(s.event(&corev1.AgentSandboxRebootedData{Reason: "daemon_hung"}), "")
	})
}

func (s *Service) rolledBack(r *Record, found int64) event {
	at, known := r.Pauses[found]
	for _, t := range r.Pauses {
		if !known && (at.IsZero() || t.Before(at)) {
			at = t
		}
	}
	if at.IsZero() {
		at = s.now()
	}
	s.log.Error("lifecycle: the sandbox came back from an older snapshot", "agent_id", r.AgentID,
		"sandbox_id", r.SandboxID, "wake_number_found", found, "wake_number", r.WakeNumber, "snapshot_at", at)
	return s.event(&corev1.AgentSandboxRolledBackData{SnapshotAt: corejson.FormatTime(at)})
}

// size keeps what the provider last said of the sandbox's size.
func (r *Record) size(vcpus, memoryGiB *float64) {
	if vcpus != nil || memoryGiB != nil {
		r.Run.VCPUs, r.Run.MemoryGiB = vcpus, memoryGiB
	}
}

// refusal asks whether the deployment lets the agent have a sandbox now. No answer is a yes.
func (s *Service) refusal(ctx context.Context, r *Record) string {
	resp, err := s.opts.Api.AllowUse(ctx, &svcv1.AllowUseRequest{Action: string(authz.SandboxesRun), AgentId: r.AgentID,
		Details: s.runDetails(ctx, r)})
	if err != nil {
		s.log.Warn("lifecycle: sandboxes.run could not be asked; allowing", "agent_id", r.AgentID, "error", err)
		return ""
	}
	if resp.GetAllowed() {
		return ""
	}
	return cmp.Or(printable(resp.GetReason()), "the deployment refused to start the sandbox")
}

func (s *Service) runDetails(ctx context.Context, r *Record) map[string]string {
	provider, ran := r.Provider, r.Run
	if r.SandboxID == "" || r.Lost {
		ran = run{}
		if spec, err := s.spec(ctx, r.AgentID); err == nil {
			provider = spec.GetSandboxProvider()
		}
	}
	size := func(v *float64) string {
		if v == nil {
			return ""
		}
		return strconv.FormatFloat(*v, 'f', -1, 64)
	}
	return map[string]string{"provider": provider, "scope": scope(provider),
		"vcpus": size(ran.VCPUs), "memoryGiB": size(ran.MemoryGiB)}
}

// spec is the agent's project, and the sandbox provider that it names now.
func (s *Service) spec(ctx context.Context, agentID string) (*svcv1.GetAgentSandboxSpecResponse, error) {
	spec, err := s.opts.Api.GetAgentSandboxSpec(ctx, &svcv1.GetAgentSandboxSpecRequest{AgentId: agentID})
	if err != nil {
		return nil, fmt.Errorf("agent sandbox spec: %w", err)
	}
	return spec, nil
}

// token is a credential of the agent for one audience, issued now.
func (s *Service) token(audience, agentID, project string) (string, error) {
	now := s.now()
	return s.opts.Keys.Issue(audience, agentID, project, now, now.Add(signedtoken.Lifetime(audience)))
}

// refused ends the wish for a sandbox that the deployment does not let run.
func (s *Service) refused(r *Record, reason string) error {
	s.log.Info("lifecycle: sandbox start refused", "agent_id", r.AgentID, "reason", reason)
	return s.done(r, func(r *Record) {
		e := s.event(&corev1.AgentSandboxFailedData{Reason: HeldRefused, Message: reason})
		if r.Wake != nil && r.Wake.Cause != "" {
			e.Cause = &r.Wake.Cause
		}
		r.owe(e, "")
		r.Wake, r.Recreate, r.Failures, r.Held, r.Problem = nil, nil, 0, HeldRefused, reason
	})
}

func (s *Service) metadata(agentID string) map[string]string {
	return map[string]string{sandboxlayout.AgentIDMetadata: agentID, "paddock_env": s.opts.Env}
}

// create makes the agent's sandbox, on the instance that the agent names now. What an earlier create left behind goes
// first, and the lost sandbox that this one replaces. An agent that is gone by now is deleted once more: a request for it
// came late.
func (s *Service) create(ctx context.Context, r *Record) error {
	spec, err := s.spec(ctx, r.AgentID)
	if status.Code(err) == codes.NotFound && r.Provider == "" {
		return errors.Join(err, s.DeleteSandbox(ctx, r.AgentID))
	}
	if err != nil {
		return err
	}
	if err := s.killAll(ctx, r); err != nil {
		return err
	}
	if err := s.save(r, func(r *Record) {
		r.SandboxID, r.Provider, r.Kind, r.Run.VCPUs, r.Run.MemoryGiB = "", spec.GetSandboxProvider(), "", nil, nil
	}); err != nil {
		return err
	}
	p, err := s.provider(ctx, r)
	if err != nil {
		return err
	}
	key := sha256.Sum256([]byte(r.Op.ID + "\x00" + r.AgentID))
	id, err := p.Create(ctx, sandbox.CreateRequest{Image: p.BaseImage, Metadata: s.metadata(r.AgentID),
		Key: hex.EncodeToString(key[:])})
	if err != nil {
		return fmt.Errorf("create sandbox: %w", err)
	}
	s.log.Info("lifecycle: sandbox created", "agent_id", r.AgentID, "sandbox_id", id, "image", p.BaseImage,
		"sandbox_provider", r.Provider)
	err = s.save(r, func(r *Record) { r.SandboxID, r.Kind, r.Runs = id, p.Kind, true })
	if errors.Is(err, errTaken) || errors.Is(err, errDeleted) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callLimit)
		defer cancel()
		return errors.Join(err, p.Kill(ctx, id))
	}
	return err
}

// replace makes a new sandbox for an agent that lost its own. It then starts like any other.
func (s *Service) replace(ctx context.Context, r *Record) error {
	if reason := s.refusal(ctx, r); reason != "" {
		return s.refused(r, reason)
	}
	if err := s.create(ctx, r); err != nil {
		return err
	}
	p, err := s.provider(ctx, r)
	if err != nil {
		return err
	}
	idle, err := s.giveIdleSleep(ctx, p, r, true)
	if err != nil {
		return err
	}
	return s.done(r, func(r *Record) {
		e := *r.Recreate
		e.OccurredAt = corejson.FormatTime(s.now())
		r.owe(e, Sleeping)
		r.Lost, r.Recreate, r.Recreated, r.Wake, r.At = false, nil, e.EventId, &wake{Trigger: triggerRecreate}, s.now()
		r.WakeNumber, r.Pauses, r.Reboots, r.IdleSleep = 0, nil, nil, idle
	})
}

// enter makes the sandbox run, writes into it what its daemon reads, and then runs a script in it. What needs no running
// sandbox is done meanwhile.
func (s *Service) enter(ctx context.Context, p sandbox.Provider, r *Record, then string, meanwhile ...func() error) (up sandbox.Resumed, out string, err error) {
	var set sandbox.Secrets
	err = together(append(meanwhile, func() (err error) {
		if up, err = p.Resume(ctx, r.SandboxID); err != nil {
			return fmt.Errorf("resume: %w", err)
		}
		return nil
	}, func() (err error) {
		set, err = s.secrets(ctx, r)
		return err
	})...)
	if err == nil {
		env := append([]string{"PADDOCK_AGENT_ID=" + r.AgentID, "PADDOCK_GATEWAY_ADDR=" + r.Hosts.GatewayAddr}, up.Env...)
		out, err = s.write(ctx, p, r, set, env, then)
	}
	return up, out, err
}

// write puts into the running sandbox what its daemon reads: its environment when the sandbox was started, the runtime's
// public keys, and paddock's credentials with the agent's secrets. A sandbox that was started has its paddockd checked
// first, and nothing runs in it unless that is its release.
func (s *Service) write(ctx context.Context, p sandbox.Provider, r *Record, set sandbox.Secrets, env []string, then string) (string, error) {
	var upload string
	err := together(func() error {
		if env == nil {
			return nil
		}
		return p.Check(ctx, r.SandboxID)
	}, func() (err error) {
		upload, err = sandbox.Files{Env: env, Keys: s.opts.Keys.PublicKeys(), Secrets: set}.Upload(ctx, p, r.SandboxID)
		return err
	})
	if err != nil {
		return "", err
	}
	res, err := p.RunRoot(ctx, r.SandboxID, sandbox.Run(upload, then))
	if err = cmp.Or(err, res.Failed()); err != nil {
		return "", fmt.Errorf("write the daemon's files and start it: %w", err)
	}
	return res.Stdout, nil
}

// together does all of them at the same time, and waits for each.
func together(do ...func() error) error {
	errs := make([]error, len(do))
	var all sync.WaitGroup
	for i, f := range do {
		all.Go(func() { errs[i] = f() })
	}
	all.Wait()
	return errors.Join(errs...)
}

// secrets are paddock's credentials for the sandbox, issued now, and the agent's secrets as they stand.
func (s *Service) secrets(ctx context.Context, r *Record) (sandbox.Secrets, error) {
	var set sandbox.Secrets
	res, err := s.opts.Api.GetSandboxSecrets(ctx, &svcv1.GetSandboxSecretsRequest{AgentId: r.AgentID})
	if err != nil {
		return set, fmt.Errorf("sandbox secrets: %w", err)
	}
	for _, sec := range res.GetSecrets() {
		b := sandbox.BoundSecret{Name: sec.GetName(), Value: sec.GetValue()}
		for _, h := range sec.GetHosts() {
			host := secretenv.SecretHost{Host: h.GetHost(), Header: h.GetHeader(), Auth: h.GetAuth(), Username: h.GetUsername()}
			b.Headers = append(b.Headers, sandbox.BoundHeader{Host: h.GetHost(), Header: host.HeaderName(), Auth: h.GetAuth(),
				Username: h.GetUsername(), HeaderValue: host.HeaderValue(sec.GetValue())})
		}
		set.Bound = append(set.Bound, b)
	}
	spec, err := s.spec(ctx, r.AgentID)
	if err != nil {
		return set, err
	}
	for _, c := range credentialHosts(r.Hosts) {
		token, err := s.token(c.audience, r.AgentID, spec.GetProjectId())
		if err != nil {
			return set, err
		}
		set.Credentials = append(set.Credentials, sandbox.Credential{Audience: c.audience, Host: c.host, Token: token})
	}
	return set, nil
}

// renewed sets when the credentials are issued again, unless the secrets changed while they were written.
func (r *Record) renewed(now time.Time) {
	if !r.Again {
		lifetime := min(signedtoken.Lifetime(signedtoken.AudienceGateway), signedtoken.Lifetime(signedtoken.AudienceModels))
		r.RenewAt = now.Add(lifetime / 2)
	}
}

const paddockd = sandbox.ScriptRoot + sandboxlayout.CurrentBinary

// wakeLine is the wake number that a start of the sandbox found in it. Every try of the same start gives the same id, and
// finds the same.
var wakeLine = regexp.MustCompile(`(?m)^wake=(\d+)\s*$`)

// giveIdleSleep tells the gateway how long the agent stays awake while it is quiet on its instance, and returns what the
// gateway knows then. An agent that is awake does not wait for the gateway.
func (s *Service) giveIdleSleep(ctx context.Context, p Opened, r *Record, wakes bool) (*time.Duration, error) {
	if !wakes && r.IdleSleep != nil && *r.IdleSleep == p.IdleSleep {
		return r.IdleSleep, nil
	}
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	_, err := s.opts.Gateway.SetInstanceIdleSleep(ctx, &svcv1.SetInstanceIdleSleepRequest{AgentId: r.AgentID,
		IdleSleepSeconds: int32(p.IdleSleep / time.Second)})
	switch {
	case err == nil:
		return &p.IdleSleep, nil
	case wakes:
		return nil, fmt.Errorf("set the idle sleep: %w", err)
	}
	s.log.Warn("lifecycle: give the idle sleep", "agent_id", r.AgentID, "error", err)
	return r.IdleSleep, nil
}

// stop pauses the sandbox: it goes to sleep, its daemon hangs for good, a wake left it half started, or a copy was made of
// it.
func (s *Service) stop(ctx context.Context, r *Record) error {
	p, err := s.provider(ctx, r)
	if err == nil {
		err = p.Pause(ctx, r.SandboxID)
	}
	if err != nil {
		return err
	}
	return s.done(r, func(r *Record) {
		now, wasAwake := s.now(), r.Awake
		r.Awake, r.Runs, r.Ready, r.Stopping, r.At = false, false, false, false, now
		r.FromDisk, r.Hung = r.FromDisk || r.Hung, false
		if !wasAwake {
			if r.Failures > 0 {
				r.At = now.Add(backoff(r.Failures))
			}
			return
		}
		if r.Pauses == nil {
			r.Pauses = map[int64]time.Time{}
		}
		r.Pauses[r.WakeNumber] = now
		delete(r.Pauses, r.WakeNumber-64)
		e := s.event(&corev1.AgentSandboxSleptData{})
		if r.Held == HeldDaemonHung {
			e = s.event(&corev1.AgentSandboxFailedData{Reason: r.Held, Message: r.Problem})
		}
		r.owe(e, Sleeping)
		r.Failures, r.Blocked = 0, false
		if r.Wake != nil {
			r.Held, r.Problem = "", ""
		}
	})
}

// keep keeps a sandbox running: its run at the provider, its credentials and the agent's secrets.
func (s *Service) keep(ctx context.Context, r *Record) error {
	p, err := s.provider(ctx, r)
	if err != nil {
		return err
	}
	sb, err := s.present(ctx, p, r)
	if err != nil {
		return err
	}
	now := s.now()
	ends := !sb.RunEnd.IsZero() && sb.RunEnd.Sub(now) <= rotateMargin
	if ends && sb.State == sandbox.StateRunning {
		if err := p.Pause(ctx, r.SandboxID); err != nil {
			return fmt.Errorf("pause at the end of the run: %w", err)
		}
	}
	if ends || sb.State == sandbox.StatePaused {
		s.log.Info("lifecycle: an awake sandbox is paused; resuming it", "agent_id", r.AgentID,
			"sandbox_id", r.SandboxID, "run_end", sb.RunEnd)
		return s.done(r, func(r *Record) { r.Runs, r.Ready, r.At, r.Failures = false, false, now, 0 })
	}
	renew := !r.RenewAt.After(now)
	if renew {
		set, err := s.secrets(ctx, r)
		if err == nil {
			_, err = s.write(ctx, p, r, set, nil, "")
		}
		if err != nil {
			return err
		}
	}
	idle, _ := s.giveIdleSleep(ctx, p, r, false)
	return s.done(r, func(r *Record) {
		if renew {
			r.renewed(now)
		}
		r.At, r.Failures, r.IdleSleep = now.Add(keepEvery), 0, idle
		if !sb.RunEnd.IsZero() && sb.RunEnd.Add(-rotateMargin).Before(r.At) {
			r.At = sb.RunEnd.Add(-rotateMargin)
		}
		if r.RenewAt.Before(r.At) {
			r.At = r.RenewAt
		}
		r.size(sb.VCPUs, sb.MemoryGiB)
	})
}

// present asks the provider for a sandbox, and in a second way when it does not find it.
func (s *Service) present(ctx context.Context, p sandbox.Provider, r *Record) (sandbox.Sandbox, error) {
	sb, err := p.KeepAlive(ctx, r.SandboxID)
	if !errors.Is(err, sandbox.ErrNotFound) {
		return sb, err
	}
	found, lerr := p.List(ctx, s.metadata(r.AgentID))
	switch {
	case lerr != nil:
		return sb, lerr
	case slices.Contains(found, r.SandboxID):
		return sb, fmt.Errorf("the provider lists the sandbox that it does not find: %v", err)
	}
	return sb, err
}

// look asks again for a sandbox that the provider did not find. After the last answer it is lost.
func (s *Service) look(ctx context.Context, r *Record) error {
	p, err := s.provider(ctx, r)
	if err != nil {
		return err
	}
	sb, err := s.present(ctx, p, r)
	if err != nil && !errors.Is(err, sandbox.ErrNotFound) {
		return err
	}
	return s.done(r, func(r *Record) {
		if err == nil {
			s.log.Info("lifecycle: missing sandbox found again", "agent_id", r.AgentID, "sandbox_id", r.SandboxID,
				"sandbox_state", sb.Reported)
			r.Missing, r.At = nil, s.now()
			if sb.State == sandbox.StatePaused {
				r.Runs, r.Ready = false, false
			}
			return
		}
		if r.Missing.Checks++; r.Missing.Checks < len(lossChecks) {
			r.At = r.Missing.Since.Add(lossChecks[r.Missing.Checks])
			return
		}
		s.lose(r, fmt.Sprintf("the sandbox provider has not found the sandbox since %s, in %d checks",
			corejson.FormatTime(r.Missing.Since), r.Missing.Checks+1))
	})
}

// lose gives the agent's sandbox up. Only what the next one needs stays known.
func (s *Service) lose(r *Record, message string) {
	s.log.Error("lifecycle: sandbox lost", "agent_id", r.AgentID, "sandbox_id", r.SandboxID, "alert", true,
		"message", message)
	*r = Record{AgentID: r.AgentID, SandboxID: r.SandboxID, Provider: r.Provider, Kind: r.Kind, Lost: true, Claim: r.Claim,
		Recreated: r.Recreated, Resumes: r.Resumes, Tell: r.Tell, TellAt: r.TellAt, State: r.State, Op: r.Op}
	r.owe(s.event(&corev1.AgentSandboxLostData{Message: message}), Lost)
}

// killAll ends every sandbox that the agent has, also one whose id never arrived.
func (s *Service) killAll(ctx context.Context, r *Record) error {
	if r.Provider == "" {
		return nil
	}
	p, err := s.provider(ctx, r)
	if err != nil {
		return err
	}
	found, err := p.List(ctx, s.metadata(r.AgentID))
	if err != nil {
		return fmt.Errorf("list sandboxes: %w", err)
	}
	if r.SandboxID != "" {
		found = append(found, r.SandboxID)
	}
	slices.Sort(found)
	for _, id := range slices.Compact(found) {
		if err := p.Kill(ctx, id); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			return fmt.Errorf("kill sandbox %s: %w", id, err)
		}
		if s.dialed != nil {
			s.dialed.close(id)
		}
	}
	return nil
}

// destroy removes everything of a deleted agent, and its record last.
func (s *Service) destroy(ctx context.Context, r *Record) error {
	if r.Fork != nil {
		if err := s.endFork(ctx, r); err != nil {
			return err
		}
	}
	_, err := s.opts.Gateway.PurgeAgent(ctx, &svcv1.PurgeAgentRequest{AgentId: r.AgentID})
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("purge the agent's log: %w", err)
	}
	if err := s.killAll(ctx, r); errors.Is(err, errInstanceGone) {
		s.log.Warn("lifecycle: the sandbox of a deleted agent is left where it is: its sandbox provider is gone",
			"agent_id", r.AgentID, "sandbox_provider", r.Provider, "sandbox_id", r.SandboxID, "error", err.Error())
	} else if err != nil {
		return err
	}
	s.log.Info("lifecycle: agent's sandboxes deleted", "agent_id", r.AgentID)
	return s.save(r, func(r *Record) { *r = Record{AgentID: r.AgentID} })
}
