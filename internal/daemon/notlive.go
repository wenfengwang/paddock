// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"time"

	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const fileClockGrain = 10 * time.Millisecond

type work struct {
	from, to time.Time
	end      string
	seen     bool
}

func workOf(mt *linkv1.MainTurn, now time.Time) work {
	from, err := corejson.ParseTime(mt.GetStartedAt())
	if err != nil {
		return work{}
	}
	w := work{from: from, to: now, end: completed(mt.GetEnd())}
	w.seen = w.end != ""
	return w
}

func completed(end *linkv1.TurnEnd) string {
	if end.GetOutcome() != string(types.OutcomeCompleted) {
		return ""
	}
	return end.GetEventId()
}

func (d *Daemon) workBegins(s *session) {
	d.workMoves++
	if s.work.from.IsZero() || s.work.seen {
		s.work = work{from: d.now()}
	}
	s.work.end = ""
}

func (d *Daemon) workEnds(s *session) {
	d.workMoves++
	s.work.to, s.work.end = d.now(), completed(s.last)
}

func (s *session) stopped() bool {
	return !s.running() && len(nextBatch(s.held)) == 0 && !s.childRuns()
}

func (d *Daemon) selfEdit() bool { return d.inUse != nil && d.inUse.Frame.GetSelfEdit() }

func (d *Daemon) look() {
	if d.looking || d.undecided || d.phase != phaseRunning || !d.selfEdit() {
		return
	}
	ended := map[*session]string{}
	for _, s := range d.sessions {
		if s.work.end != "" && !s.work.seen && s.stopped() {
			ended[s] = s.work.end
		}
	}
	if len(ended) == 0 {
		return
	}
	d.looking = true
	ctx, decisions, moves := d.ctx, d.decisions, d.workMoves
	d.bg.Go(func() {
		n, err := d.dir.NotLive(ctx)
		d.post(func() { d.looked(ended, decisions, moves, n, err) })
	})
}

func (d *Daemon) looked(ended map[*session]string, decisions, moves int, n *directory.NotLive, err error) {
	d.looking = false
	if errors.Is(err, directory.ErrUndecided) {
		d.undecided = decisions == d.decisions
		return
	}
	if err != nil {
		d.log.Warn("daemon: what is not live", "err", err)
	}
	if overtaken := moves != d.workMoves || decisions != d.decisions; n != nil && overtaken {
		return
	}
	for s, end := range ended {
		s.work.seen = s.work.end == end
	}
	if n != nil {
		d.tellNotLive(n)
	}
}

func (d *Daemon) decided() {
	d.undecided = false
	d.decisions++
	for _, s := range d.sessions {
		s.work.seen = false
	}
}

func (d *Daemon) tellNotLive(n *directory.NotLive) {
	var last *session
	for _, s := range d.inOrder() {
		if s.work.from.IsZero() || n.Changed.Add(fileClockGrain).Before(s.work.from) {
			continue
		}
		if !s.stopped() {
			return
		}
		if !n.Changed.After(s.work.to) && (last == nil || s.work.to.After(last.work.to)) {
			last = s
		}
	}
	if last == nil || last.work.end == "" || !d.selfEdit() {
		return
	}
	end := last.work.end
	d.queueNotice(last, "change_not_live", n.Text, &end, nil)
	d.dir.Told(n)
}
