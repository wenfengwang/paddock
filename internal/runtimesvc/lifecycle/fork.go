// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const forkMaxBytes = 50 << 30

var errSourceGone = errors.New("the source was deleted")

// ForkAgent claims an agent as a copy of source, which is lent to it: until the copy has ended, nothing else touches the
// source's sandbox. A request that is repeated finds its claim, once the gateway has confirmed it.
func (s *Service) ForkAgent(ctx context.Context, source, agentID, claim, stopEvent string) error {
	if !ids.Valid("agt", source) || !ids.Valid("agt", agentID) || source == agentID {
		return fmt.Errorf("%w: agents %q and %q", ErrInvalid, source, agentID)
	}
	if !ids.Valid("evt", claim) || !ids.Valid("evt", stopEvent) {
		return fmt.Errorf("%w: claim_token %q, stop_event_id %q", ErrInvalid, claim, stopEvent)
	}
	r, begun, err := s.claim(ctx, source, agentID, claim, stopEvent)
	if err != nil || !begun {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callLimit)
	defer cancel()
	spec, err := s.spec(ctx, source)
	if err == nil {
		_, err = s.opts.Gateway.BeginFork(ctx, &svcv1.BeginForkRequest{SourceAgentId: source, AgentId: agentID,
			OpId: r.Fork.Op, ProjectId: spec.GetProjectId()})
	}
	if err != nil {
		if e := s.undo(ctx, r); e != nil {
			s.log.Warn("lifecycle: undo a fork; trying again when its lease ends", "agent_id", agentID,
				"source", source, "error", e)
		}
		return err
	}
	err = s.save(r, func(r *Record) { r.Fork.Begun = true })
	if errors.Is(err, errTaken) {
		return fmt.Errorf("%w: the fork into %s was given up", ErrBusy, agentID)
	}
	if err != nil && !r.Deleted {
		return err
	}
	s.log.Info("lifecycle: fork begun", "source", source, "agent_id", agentID, "op_id", r.Fork.Op)
	s.asking.RLock()
	defer s.asking.RUnlock()
	if s.ctx.Err() == nil {
		s.wg.Go(func() { s.work(r) })
	}
	return nil
}

func (s *Service) claim(ctx context.Context, source, agentID, claim, stopEvent string) (*Record, bool, error) {
	s.asking.RLock()
	defer s.asking.RUnlock()
	if s.stopping.Err() != nil {
		return nil, false, ErrStopping
	}
	return s.take(ctx, agentID, source, func(r, src *Record) error {
		switch {
		case r.Claim == claim && r.Fork != nil && !r.Fork.Begun:
			return fmt.Errorf("%w: the fork into %s is not confirmed yet", ErrBusy, agentID)
		case r.Claim == claim:
			return errUnchanged
		case !r.empty():
			return fmt.Errorf("%w: agent %s has a sandbox record already", ErrInvalid, agentID)
		}
		if err := src.exists(); err != nil {
			return err
		}
		if s.busy(src) || src.Fork != nil || src.Stopping || src.halfStarted() || src.Awake && !src.ready() ||
			len(src.Tell) > 0 {
			return fmt.Errorf("%w: %s", ErrBusy, source)
		}
		src.LentTo, src.Op = agentID, nil
		r.Claim, r.Hosts, r.At = claim, s.configHosts(), s.now()
		r.Fork = &fork{Source: source, Op: ids.New("op"), Stop: stopEvent}
		return nil
	})
}

// undo takes back a fork that the gateway has not confirmed, as if it had never been asked for.
func (s *Service) undo(ctx context.Context, r *Record) error {
	if err := s.endFork(ctx, r); err != nil {
		return err
	}
	return s.save(r, func(r *Record) { *r = Record{AgentID: r.AgentID} })
}

// endFork gives the source back, and has the gateway forget the copy.
func (s *Service) endFork(ctx context.Context, r *Record) error {
	source := r.Fork.Source
	if err := s.saveBoth(r, source, func(r, src *Record) { s.giveBack(src, r) }); err != nil {
		return err
	}
	s.begin(ctx, source)
	if _, err := s.opts.Gateway.EndFork(ctx, &svcv1.EndForkRequest{AgentId: r.AgentID, OpId: r.Fork.Op}); err != nil {
		return fmt.Errorf("end the fork of %s: %w", r.AgentID, err)
	}
	return nil
}

// giveBack ends the loan of a source. Its own next step stops its sandbox, and then does what was asked meanwhile.
func (s *Service) giveBack(src, r *Record) {
	if src.LentTo != r.AgentID {
		return
	}
	if src.LentTo, src.At = "", s.now(); r.Fork.Problem != "" {
		if src.Awake {
			s.stopped(src, r.Fork.Stop)
		}
		src.Stopping = src.SandboxID != ""
	}
	src.Tell = append(src.Tell, owed{EndFork: r.Fork.Op})
}

// stopped writes down that the source's processes ended. It starts from its disk when it is next started.
func (s *Service) stopped(src *Record, eventID string) {
	e, has := s.event(&corev1.AgentSandboxRebootedData{Reason: "cold_boot"}), src.SandboxID != ""
	e.EventId = eventID
	src.owe(e, "")
	if src.Awake {
		src.owe(s.event(&corev1.AgentSandboxSleptData{}), Sleeping)
	}
	src.Awake, src.Ready, src.Runs, src.FromDisk, src.Hosts = false, false, has, has, s.configHosts()
}

// lent reads the source of a copy that is being made.
func (s *Service) lent(ctx context.Context, r *Record) (*Record, error) {
	src, err := s.store.get(ctx, r.Fork.Source)
	if err == nil && (src == nil || src.LentTo != r.AgentID) {
		err = errSourceGone
	}
	return src, err
}

// unfork ends a fork that the gateway has not confirmed, as if nobody had asked, and one that failed with a lost copy.
func (s *Service) unfork(ctx context.Context, r *Record) error {
	if !r.Fork.Begun {
		return s.undo(ctx, r)
	}
	source := r.Fork.Source
	if err := s.saveBoth(r, source, func(r, src *Record) { s.giveBack(src, r) }); err != nil {
		return err
	}
	s.begin(ctx, source)
	if err := s.killAll(ctx, r); err != nil {
		return err
	}
	return s.done(r, func(r *Record) {
		end := owed{EndFork: r.Fork.Op}
		r.SandboxID = ""
		s.lose(r, "the fork from "+source+" failed: "+r.Fork.Problem)
		r.Tell = append(r.Tell, end)
	})
}

// copy makes the agent from its source; it then starts like any other. A copy is not made twice, because the source has
// gone on since: when it failed, or its process ended, the agent is lost.
func (s *Service) copy(ctx context.Context, r *Record) error {
	if err := s.save(r, func(r *Record) { r.Fork.Problem = "the operation was interrupted" }); err != nil {
		return err
	}
	var src *Record
	if err := within(ctx, s.t.Step, func(ctx context.Context) (err error) {
		src, err = s.stopSource(ctx, r)
		return err
	}); err != nil {
		return err
	}
	log, err := s.opts.Gateway.CopyLog(ctx, &svcv1.CopyLogRequest{SourceAgentId: src.AgentID, AgentId: r.AgentID,
		OpId: r.Fork.Op, StopEventId: r.Fork.Stop})
	if err != nil {
		return fmt.Errorf("copy the log: %w", err)
	}
	if err := within(ctx, s.t.Step, func(ctx context.Context) error { return s.serveBoth(ctx, src, r) }); err != nil {
		return err
	}
	if src.SandboxID != "" {
		if err := s.copyHome(ctx, src, r, log.GetSessions()); err != nil {
			return err
		}
	}
	if err := s.doneBoth(r, src.AgentID, func(r, src *Record) {
		s.giveBack(src, r)
		r.Tell = append(r.Tell, owed{EndFork: r.Fork.Op})
		r.Fork, r.Wake, r.RestartDaemon, r.At = nil, &wake{Trigger: TriggerFork}, true, s.now()
	}); err != nil {
		return err
	}
	s.begin(ctx, src.AgentID)
	return nil
}

// stopSource ends every process of the source, so that nothing changes its files and its log while they are copied. Its
// log says so at once, because the copy of the log ends with that.
func (s *Service) stopSource(ctx context.Context, r *Record) (*Record, error) {
	src, err := s.lent(ctx, r)
	if err != nil {
		return nil, err
	}
	if src.SandboxID != "" {
		p, err := s.provider(ctx, src)
		if err == nil {
			err = p.Reboot(ctx, src.SandboxID)
		}
		if err != nil {
			return nil, fmt.Errorf("stop the source's sandbox: %w", err)
		}
	}
	change := func(f func(src *Record)) error {
		src, err = s.store.update(ctx, r.Fork.Source, "", func(src, _ *Record) error {
			if src.LentTo != r.AgentID {
				return errSourceGone
			}
			f(src)
			return nil
		})
		return err
	}
	if err := change(func(src *Record) { s.stopped(src, r.Fork.Stop) }); err != nil {
		return nil, err
	}
	if err := s.say(ctx, src); err != nil {
		return nil, fmt.Errorf("tell the stop of the source: %w", err)
	}
	return src, change((*Record).told)
}

// serveBoth makes the copy's sandbox, and starts the service in both that reads and writes the files.
func (s *Service) serveBoth(ctx context.Context, src, r *Record) error {
	if reason := s.refusal(ctx, r); reason != "" {
		return fmt.Errorf("the deployment refused to start the sandbox: %s", reason)
	}
	if err := s.create(ctx, r); err != nil {
		return err
	}
	up, err := s.serve(ctx, r)
	if err == nil {
		err = s.save(r, func(r *Record) { r.size(up.VCPUs, up.MemoryGiB) })
	}
	if err != nil || src.SandboxID == "" {
		return err
	}
	if _, err := s.serve(ctx, src); err != nil {
		return fmt.Errorf("start the source's sandbox service: %w", err)
	}
	return nil
}

func (s *Service) serve(ctx context.Context, r *Record) (sandbox.Resumed, error) {
	p, err := s.provider(ctx, r)
	if err != nil {
		return sandbox.Resumed{}, err
	}
	up, _, err := s.enter(ctx, p, r, daemonrelease.SandboxScript(paddockd))
	return up, err
}

// copyHome streams the source's home into the new sandbox, where each session's directory gets the session's new name.
func (s *Service) copyHome(ctx context.Context, src, r *Record, sessions map[string]string) error {
	from, err := s.sandboxConn(ctx, src.SandboxID)
	if err != nil {
		return err
	}
	to, err := s.sandboxConn(ctx, r.SandboxID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	unreached := time.AfterFunc(s.t.FileWait, func() { cancel(errors.New("a sandbox service did not answer")) })
	defer unreached.Stop()
	read, err := svcv1.NewRuntimeClient(from).ReadTree(ctx, &svcv1.ReadTreeRequest{Path: sandboxlayout.UserHome,
		MaxBytes: forkMaxBytes, Exclude: []string{".paddock/README.md", ".paddock/status"}}, grpc.WaitForReady(true))
	if err != nil {
		return fmt.Errorf("read the source's %s: %w", sandboxlayout.UserHome, err)
	}
	write, err := svcv1.NewRuntimeClient(to).WriteTree(ctx, grpc.WaitForReady(true))
	if err != nil {
		return fmt.Errorf("write the new sandbox's %s: %w", sandboxlayout.UserHome, err)
	}
	header := &svcv1.WriteTreeHeader{Path: sandboxlayout.UserHome, Renames: map[string]string{},
		MaxBytes: forkMaxBytes, RequireEmpty: true}
	for from, to := range sessions {
		header.Renames[path.Join(".paddock", "sessions", from)] = path.Join(".paddock", "sessions", to)
	}
	next := &svcv1.WriteTreeRequest{Part: &svcv1.WriteTreeRequest_Header{Header: header}}
	for write.Send(next) == nil {
		c, err := read.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the source's %s: %w", sandboxlayout.UserHome, err)
		}
		unreached.Stop()
		next = &svcv1.WriteTreeRequest{Part: &svcv1.WriteTreeRequest_Data{Data: c.GetData()}}
	}
	res, err := write.CloseAndRecv()
	if err != nil {
		return fmt.Errorf("write the new sandbox's %s: %w", sandboxlayout.UserHome, err)
	}
	s.log.Info("lifecycle: copied the source's files", "source", src.AgentID, "agent_id", r.AgentID,
		"bytes", res.GetBytes())
	return nil
}
