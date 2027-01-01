// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/link"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	trialHome     = ".trial"
	trialAttempts = 3
	trialTime     = 3 * time.Minute
	againTime     = time.Minute
	noWord        = "The model gave no word within three minutes."
)

// verdict is what is known about whether a harness starts on the live version.
type verdict int

const (
	verdictOpen verdict = iota
	verdictWorks
	verdictFails
	verdictUnsure
)

// trial is what the attempts with one version share.
type trial struct {
	version *directory.Version
	mask    *errorMask
	last    *corev1.HarnessError
	tries   int
}

func (tr *trial) outOfTime() *corev1.HarnessError {
	if tr.last == nil {
		return &corev1.HarnessError{Type: string(types.ErrorHarnessFailed), Message: noWord}
	}
	out := &corev1.HarnessError{Type: tr.last.Type, Message: noWord + " The last error: " + tr.last.Message, HttpStatus: tr.last.HttpStatus}
	if c := out.HttpStatus; c != nil && !strings.Contains(tr.last.Message, fmt.Sprint(*c)) {
		out.Message += fmt.Sprintf(" (HTTP %d)", *c)
	}
	return out
}

// changes says whether the live version is another one for the session than the last good one.
func (d *Daemon) changes(s *session) bool {
	if u := d.inUse; s.compared != u || s.comparedAt != s.rev {
		s.compared, s.comparedAt = u, s.rev
		s.differs = u.Good == nil || d.about(u.Live) != d.about(u.Good) || !proto.Equal(d.config(s, u.Live), d.config(s, u.Good))
	}
	return s.differs
}

// untried says that nobody knows yet whether a harness starts on the live version. The sessions that it changes
// something for wait until somebody does.
func (d *Daemon) untried() bool { return d.inUse.Good != nil && d.verdict == verdictOpen }

// tryVersions tries every version that goes live, outside of the conversations.
func (d *Daemon) tryVersions() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clearTrial()
	for d.until(func() bool { return d.ready() && d.untried() && slices.ContainsFunc(d.inOrder(), d.changes) }) {
		d.tryVersion()
		d.stepped()
	}
}

// tryVersion gives the live version its attempts, and then the last good one. When the model answers on that one, what
// was wrong may have ended in between, so the live one is tried once more: only when that fails as well is it at fault,
// and the gateway goes back.
func (d *Daemon) tryVersion() {
	ctx, cancel := context.WithCancel(d.ctx)
	defer cancel()
	d.trial = cancel
	defer func() { d.trial = nil }()
	with := d.triers()
	times := max(trialAttempts, len(with))
	live, good := &trial{version: d.inUse.Live, mask: &errorMask{}}, &trial{version: d.inUse.Good, mask: &errorMask{}}

	d.attempts(ctx, live, with, times, trialTime)
	if ctx.Err() != nil {
		return
	}
	switch _, down := d.attempts(ctx, good, with, times, trialTime); {
	case ctx.Err() != nil:
		return
	case down != nil:
		d.verdict = verdictUnsure
		return
	}
	if s, failure := d.attempts(ctx, live, with, len(with), againTime); ctx.Err() == nil {
		d.verdict, d.found = verdictFails, &linkv1.ReportVersionRequest{Commit: live.version.Commit, SessionId: s.id, Error: failure}
	}
}

// triers are the sessions with whose settings a version is tried: for each harness the newest one that the live version
// changes something for, and rather one that waits for it.
func (d *Daemon) triers() []*session {
	with := map[harnesses.Harness]*session{}
	for _, s := range d.inOrder() {
		if old := with[s.harness()]; d.changes(s) && (old == nil || len(s.held) > 0 || len(old.held) == 0) {
			with[s.harness()] = s
		}
	}
	return slices.SortedFunc(maps.Values(with), func(a, b *session) int { return cmp.Compare(b.id, a.id) })
}

// attempts says with whose settings the last attempt was made, and what kept the model from giving a word.
func (d *Daemon) attempts(ctx context.Context, tr *trial, with []*session, times int, in time.Duration) (*session, *corev1.HarnessError) {
	limit, stop := clock.WithTimeout(ctx, d.cfg.Clock, in)
	defer stop()
	for end := tr.tries + times; ; {
		s := with[tr.tries%len(with)]
		tr.tries++
		err := d.attempt(limit, s, tr)
		if err == nil {
			return s, nil
		}
		if limit.Err() == nil && err != errSaid {
			tr.last = turnError(err)
		}
		why := tr.last
		if limit.Err() != nil {
			why = tr.outOfTime()
		}
		failure := &corev1.HarnessError{Type: why.Type, Message: tr.mask.text(d.env.Values(), why.Message), HttpStatus: why.HttpStatus}
		if ctx.Err() == nil {
			commit := tr.version.Commit
			d.log.Warn("daemon: no word of the model on a version", "commit", commit, "session", s.id, "attempt", tr.tries, "err", failure.GetMessage())
			if commit == d.inUse.Live.Commit {
				d.store(d.event(nil, nil, nil, systemActor, nil, &corev1.AgentCommitStartFailedData{Commit: commit, SessionId: s.id, Attempt: int64(tr.tries), Error: failure}))
			}
		}
		if limit.Err() != nil || tr.tries == end {
			return s, failure
		}
	}
}

// attempt starts a harness on the version with the session's settings, in a home and a conversation of its own, and waits
// for the model's first sign.
func (d *Daemon) attempt(ctx context.Context, s *session, tr *trial) error {
	defer d.clearTrial()
	kind, config, l := s.harness(), d.config(s, tr.version), d.launch(s.state)
	l.Home, l.ToolServer = filepath.Join(d.cfg.HomeRoot, trialHome), nil
	over, why := false, error(nil)
	o := adapter.Options{Report: func(ev adapter.Event) {
		d.post(func() {
			if !over {
				over, why = tr.hears(ev)
			}
		})
	}}
	h := &harness{about: d.about(tr.version), loadsMemory: harnesses.LoadsMemory(kind, config.GetEnv())}
	now, _ := d.filled(tr.mask, config)
	refused, err := d.openHarness(ctx, s, h, l, tr.mask, o, now, &corev1.Config{Model: config.Model})
	if err != nil {
		return err
	}
	defer d.off(func() {
		if err := h.Close(); err != nil {
			d.log.Warn("daemon: closing a trial's harness", "session", s.id, "err", err)
		}
	})
	if failure := d.refusal(kind, h, config, d.modelOfHarness(ctx, kind, h, config), refused); failure != nil {
		return failure
	}
	question := adapter.Message{Message: &corev1.Message{Id: ids.New("msg"), Kind: string(types.KindUserText),
		Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: "Reply with one word, and use no tool."}}}}
	d.off(func() { err = h.StartTurn([]adapter.Message{question}) })
	if err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { d.post(func() {}) })()
	d.until(func() bool { return over || ctx.Err() != nil })
	switch {
	case !over:
		<-ctx.Done()
		return ctx.Err()
	case why == nil && tr.version.Commit == d.inUse.Live.Commit:
		d.starts(tr.version.Commit, s)
	}
	return why
}

// clearTrial deletes the home of an attempt, also one that a killed daemon left.
func (d *Daemon) clearTrial() {
	d.off(func() {
		if err := d.cfg.User.Do(func() error { return os.RemoveAll(filepath.Join(d.cfg.HomeRoot, trialHome)) }); err != nil {
			d.log.Warn("daemon: deleting the home of a trial", "err", err)
		}
	})
}

// errSaid is a turn that failed with what trial.last has.
var errSaid = errors.New("the turn failed")

// hears says whether the attempt is over with what the harness reports: with the model's first sign, or with what came
// in its place.
func (tr *trial) hears(ev adapter.Event) (over bool, why error) {
	switch data := ev.Data.(type) {
	case *corev1.MessageAcceptedData:
		if errors.Is(ev.Err, adapter.ErrEnded) {
			return true, errors.New("The harness ended without a word of the model.")
		}
		return ev.Err != nil, ev.Err
	case *corev1.SessionErrorRaisedData:
		if ev.ThreadID == types.MainThreadID {
			tr.last = said(data)
		}
	case *corev1.SessionTurnEndedData:
		switch {
		case ev.ThreadID != types.MainThreadID:
		case checkTurnError(data.GetError()) != nil:
			return true, errors.New("The turn ended without a word of the model.")
		default:
			tr.last = data.Error
			return true, errSaid
		}
	}
	return sign(ev), nil
}

func sign(ev adapter.Event) bool {
	if ev.ThreadID != types.MainThreadID {
		return false
	}
	switch e := ev.Data.(type) {
	case *corev1.MessagePartialData, *corev1.SessionQuestionAskedData:
		return true
	case *corev1.MessageCreatedData:
		return e.GetMessage().GetToolResult() == nil
	}
	return false
}

// signed is the model's first word in a turn.
func (d *Daemon) signed(s *session, t *openTurn) {
	if t.signed {
		return
	}
	t.signed = true
	if live := d.inUse.Live.Commit; d.verdict != verdictWorks && t.version == live && d.changes(s) {
		d.starts(live, s)
	}
}

// runs is the version that a turn of the session's harness runs on, if it is certain.
func (d *Daemon) runs(s *session) string {
	if h := s.h; !d.due(s) && !h.changing && !h.waits && !h.refuses && !d.outdated(s) {
		return h.version.Commit
	}
	return ""
}

func (d *Daemon) starts(commit string, s *session) {
	d.verdict, d.found = verdictWorks, &linkv1.ReportVersionRequest{Commit: commit, SessionId: s.id}
	d.endTrial()
}

func (d *Daemon) endTrial() {
	if d.trial != nil {
		d.trial()
	}
}

// tellVersions tells the gateway what was found out about a version, once it has the log of what led to it.
func (d *Daemon) tellVersions() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for d.until(func() bool { return d.found != nil }) {
		r, acked := d.found, d.link.Acked()
		var err error
		d.off(func() {
			select {
			case <-acked:
			case <-d.ctx.Done():
			}
			err = link.Call(d.ctx, d.cfg.Clock, func(ctx context.Context) error {
				_, err := d.cfg.Gateway.ReportVersion(ctx, r)
				return err
			})
		})
		if err != nil {
			d.log.Error("daemon: reporting a version", "commit", r.GetCommit(), "session", r.GetSessionId(), "started", r.GetError() == nil, "err", err)
		}
		if d.found == r {
			d.found = nil
		}
		d.stepped()
	}
}
