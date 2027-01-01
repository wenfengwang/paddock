// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"maps"
	"slices"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const besidePeriod = 10 * time.Second

// side is a child thread or a task, which goes on beside the main thread. A thread is kept until it ends, also when its
// harness is closed, because the next one can go on with it.
type side struct {
	id         string
	kind       string
	name       string
	task       bool
	thread     string // of a task
	background bool
	began      bool // a thread that had a turn runs only while it has one
	missing    bool // the harness has left it out once
	gone       bool // the harness has left it out twice, and the log has its end
	stop       *stopInfo
}

func (x *side) key() string {
	if x.task {
		return "task:" + x.id
	}
	return "thread:" + x.id
}

func (x *side) word() string {
	if x.task {
		return taskWord(x.kind)
	}
	return threadWord(x.kind)
}

func (s *session) runs(x *side) bool {
	return !x.gone && (x.task || !x.began || s.turns[x.id] != nil)
}

// beside gives the child threads and then the tasks that run.
func (s *session) beside() []*side {
	var out []*side
	for _, task := range []bool{false, true} {
		for _, key := range slices.Sorted(maps.Keys(s.sides)) {
			if x := s.sides[key]; x.task == task && s.runs(x) {
				out = append(out, x)
			}
		}
	}
	return out
}

func (s *session) stopOf(key string) *stopInfo {
	if x := s.sides[key]; x != nil {
		return x.stop
	}
	return nil
}

// stopOfThread is the stop that names it, or the session's for the main thread and a child that runs in its turn.
func (s *session) stopOfThread(id string) *stopInfo {
	stop, x := s.stopOf("thread:"+id), s.sides["thread:"+id]
	if stop == nil && (x == nil || !x.background) {
		return s.stop
	}
	return stop
}

func (s *session) childRuns() bool {
	return slices.ContainsFunc(s.beside(), func(x *side) bool { return !x.task })
}

// lookAfter asks a harness what runs in it, for as long as something does beside its main thread, and once more after
// whatever it reports: it can have begun something that it did not tell of.
func (d *Daemon) lookAfter(s *session, h *harness) {
	d.mu.Lock()
	defer d.mu.Unlock()
	closed := func() bool { return s.h != h || d.ctx.Err() != nil }
	for heard := 0; ; {
		d.until(func() bool { return closed() || h.heard != heard || len(s.beside()) > 0 })
		d.within(besidePeriod, closed)
		if closed() {
			return
		}
		asked, asOf, work, err := s.beside(), s.stored, (*corev1.LiveWork)(nil), error(nil)
		heard = h.heard
		d.off(func() {
			ctx, cancel := clock.WithTimeout(d.ctx, d.cfg.Clock, besidePeriod)
			defer cancel()
			work, err = h.Work(ctx)
		})
		if err != nil {
			d.log.Debug("daemon: the harness does not say what runs", "session", s.id, "err", d.redact(s, err.Error()))
			continue
		}
		if !closed() && d.saysOfWork(s, h, work, asOf) {
			d.sendLive(&linkv1.LiveReport{SessionId: s.id, Work: h.work, AsOf: h.workAsOf})
		}
		runs := map[string]bool{}
		for _, t := range work.GetThreads() {
			runs["thread:"+t.Id] = t.Running
		}
		for _, t := range work.GetTasks() {
			runs["task:"+t.Id] = true
		}
		for _, x := range asked {
			switch {
			case closed() || s.sides[x.key()] != x || !s.runs(x):
			case runs[x.key()]:
				x.missing = false
			case !x.missing:
				x.missing = true
			default:
				d.killed(s, x)
			}
		}
		d.stepped()
	}
}

// killed writes the end of what has gone without one. If the harness still reports its end, that one counts.
func (d *Daemon) killed(s *session, x *side) {
	const reason = "not_running"
	x.gone = true
	if x.task {
		d.store(d.event(s, &x.thread, nil, systemActor, nil, &corev1.SessionTaskKilledData{TaskId: x.id, Reason: reason}))
		return
	}
	turn := d.turnOf(s, x.id)
	if turn != nil {
		s.forgetQuestions(*turn)
	}
	d.store(d.event(s, &x.id, turn, systemActor, nil, &corev1.SessionThreadKilledData{Reason: reason}))
}

// alone leaves the session with its main thread, because the harness of all the others is gone.
func (s *session) alone() {
	maps.DeleteFunc(s.turns, func(thread string, _ *openTurn) bool { return thread != types.MainThreadID })
	maps.DeleteFunc(s.sides, func(_ string, x *side) bool { return x.task })
	for _, x := range s.sides {
		x.began, x.missing, x.gone, x.stop = true, false, false, nil
	}
}
