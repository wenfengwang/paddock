// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	"github.com/wenfengwang/paddock/internal/daemon/link"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

const (
	PlannedExitWait = 30 * time.Second
	HoldPeriod      = 6 * time.Minute
)

var (
	ErrRestart    = errors.New("daemon: planned restart")
	ErrUpdate     = errors.New("daemon: exiting for an update")
	ErrUnheard    = errors.New("daemon: exiting for an update before any gateway has taken it")
	ErrAckTimeout = errors.New("daemon: the planned restart's frames were not acknowledged in time; exiting as a crash")
)

// Restart ends the daemon as planned: once the inbox functions have ended, it ends the open turns and waits until the
// gateway has everything.
func (d *Daemon) Restart() {
	d.post(func() {
		if d.leaving {
			d.log.Info("daemon: a planned restart while exiting; the exit under way goes on")
			return
		}
		d.leaving = true
		if d.functionRuns() {
			d.log.Info("daemon: the planned restart waits for the inbox functions that run")
		}
		d.cfg.Clock.AfterFunc(d.runLimit, func() { d.post(func() { d.phase = max(d.phase, phaseExiting) }) })
		d.bg.Go(d.leave)
	})
}

func (d *Daemon) leave() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.until(func() bool { return !d.functionRuns() || d.phase == phaseExiting })
	d.phase = phaseExiting
	d.cfg.Clock.AfterFunc(PlannedExitWait, func() { d.end(ErrAckTimeout) })
	for _, s := range d.inOrder() {
		d.until(func() bool { return s.deleted() || s.start == nil && !s.awaits() })
		if s.main() == nil || s.deleted() {
			continue
		}
		d.cutOff(s, "daemon_restart", nil, goneAtExit(s))
		s.live.stopAll()
		if s.h != nil {
			s.h.stale = true
		}
	}
	d.until(func() bool { return d.found == nil })
	d.phase = phaseDone
	d.off(func() {
		if d.link.WaitAcked(d.ctx) == nil {
			d.end(ErrRestart)
		}
	})
}

// Hold answers with the agent's secrets as they are now. The sandbox service, which is not root, cannot read them.
func (d *Daemon) Hold(source string, r holdreport.Report) holdreport.Answer {
	d.post(func() { d.setHold(source, r) })
	secrets, err := secretenv.Read(d.cfg.SecretEnv)
	if err != nil {
		return holdreport.Answer{Error: err.Error()}
	}
	return holdreport.Answer{Env: secrets.Env(d.cfg.GitCredential)}
}

func (d *Daemon) Release(source string) {
	d.post(func() { d.setHold(source, holdreport.Report{}) })
}

func (d *Daemon) setHold(source string, r holdreport.Report) {
	if r.Execs > 0 || r.PTYs > 0 {
		d.holders[source] = r
	} else {
		delete(d.holders, source)
	}
	if r.TouchAge == nil {
		return
	}
	if until := d.now().Add(HoldPeriod - *r.TouchAge); until.After(d.holdUntil) && until.After(d.now()) {
		d.holdUntil = until
		d.cfg.Clock.AfterFunc(until.Sub(d.now()), func() { d.post(func() {}) })
	}
}

func (d *Daemon) holds() []string {
	var execs, ptys bool
	for _, r := range d.holders {
		execs = execs || r.Execs > 0
		ptys = ptys || r.PTYs > 0
	}
	out := []string{}
	if execs {
		out = append(out, "exec")
	}
	if ptys {
		out = append(out, "pty")
	}
	if d.now().Before(d.holdUntil) {
		out = append(out, "activity")
	}
	if d.trial != nil || d.dir.Sending() {
		out = append(out, "commit")
	}
	if d.settingUp {
		out = append(out, "setup")
	}
	return out
}

func (d *Daemon) idleNow() bool {
	if d.arriving != nil || d.settingUp || d.setupDue() || d.functionRuns() || d.trial != nil || d.found != nil || d.looking {
		return false
	}
	for _, s := range d.sessions {
		if !d.idle(s) {
			return false
		}
	}
	return true
}

func (d *Daemon) ignoreIfExiting(in link.Inbound) bool {
	if d.phase < phaseExiting {
		return false
	}
	if f, ok := in.(link.Frame); ok && f.Frame.GetRequest() != nil {
		return false
	}
	return true
}
