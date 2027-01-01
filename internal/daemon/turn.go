// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/modelcatalog/remedy"
)

// setTimeout is how long a harness has for the settings before a turn.
const setTimeout = 30 * time.Second

var errClosed = errors.New("the harness is closed")

// turnSettings are those without which no turn may start.
var turnSettings = []string{"model", "smallModel", "permissionMode", "rules", "effort"}

func (d *Daemon) apply(s *session) { d.settle(s, true) }

// renew starts the process that some settings wait for.
func (d *Daemon) renew(s *session) { d.settle(s, false) }

// settle has a harness run with the session's settings: the one that runs takes them, or a new one starts with them. The
// log is told of a harness that is the first, of settings that are due, and otherwise of what is news.
func (d *Daemon) settle(s *session, due bool) (*corev1.Config, adapter.Refused, error) {
	h, v, cause := s.h, d.version(s), s.cause
	tell := due || s.due || s.untold || h == nil && (s.before == nil || !s.before.rested || s.before.version.Commit != v.Commit)
	if due && cause == nil && v == d.inUse.Live && v.Commit != h.version.Commit {
		cause = d.inUse.Frame.Cause
	}
	config, had := d.config(s, v), map[string]any(nil)
	s.due, s.cause, s.untold = false, nil, false
	fail := func(err error) (*corev1.Config, adapter.Refused, error) {
		s.cause, s.untold = cmp.Or(s.cause, cause), tell
		return config, nil, err
	}
	if h != nil && !h.ended {
		was, refused, err := d.set(s, h, v, config, due)
		switch {
		case s.deleted() || h.stale:
			return config, nil, errClosed
		case s.main() == nil && h.ended:
			had = was
		case err != nil:
			return fail(fmt.Errorf("could not prepare the harness: %w", err))
		default:
			d.configApplied(s, config, cause, was, refused, tell)
			return config, refused, nil
		}
	}
	d.close(s)
	refused, err := d.open(s, v, config)
	if err != nil {
		return fail(err)
	}
	since := d.since(s.state.GetLastApplied(), config)
	maps.Copy(since, had)
	if !d.configApplied(s, config, cause, since, refused, tell) {
		d.reportLive(s)
	}
	return config, refused, nil
}

// set gives the settings to the harness that runs. When some of them wait for a new process, and nothing runs that it
// would end, the harness has ended with that.
func (d *Daemon) set(s *session, h *harness, v *directory.Version, config *corev1.Config, due bool) (had map[string]any, refused adapter.Refused, err error) {
	now, kept := d.filled(s.mask, config)
	limit, waits := setTimeout, false
	if due {
		limit = math.MaxInt64 // what is installed takes its time
	}
	h.version, h.changing = v, true
	d.off(func() {
		ctx, cancel := context.WithTimeout(s.ctx, limit)
		defer cancel()
		had, refused, waits, err = h.Set(ctx, now)
	})
	h.changing, h.waits, h.ended = false, h.waits || waits || err != nil, h.ended || errors.Is(err, adapter.ErrEnded)
	refused, h.barred = barred(refused)
	maps.Copy(refused, kept)
	s.filed = filed(s.filed, now, refused, !h.waits)
	if h.waits && !h.ended && s.main() == nil {
		idle, heard := false, h.heard
		d.off(func() { idle = h.Idle() })
		h.asked, h.ended = heard, idle && h.heard == heard
	}
	if h.reportAgain && !d.due(s) {
		d.reportLive(s)
	}
	return had, refused, err
}

// begin starts a turn with what waits, on a harness that runs with the settings.
func (d *Daemon) begin(s *session) {
	rev, news, head := s.rev, s.news, s.next()
	config, refused, err := d.settle(s, false)
	h, runs := s.h, ""
	if err == nil {
		runs = d.modelOfHarness(s.ctx, s.harness(), h, config)
	}
	switch {
	case s.deleted() || s.running() || !d.startable(s):
		return
	case err != nil:
		if msgs := s.batch(); len(msgs) > 0 {
			d.failStart(s, msgs, turnError(err))
		} else if s.news == news {
			s.tried = news
		}
		return
	case d.due(s) || h.stale || h.ended || s.rev != rev || s.next() != head:
		return
	}
	msgs := s.batch()
	if failure := d.refusal(s.harness(), h, config, runs, refused); failure != nil {
		d.failStart(s, msgs, turnError(failure))
		return
	}
	if !msgs[0].compact() {
		d.noticeSandboxChange(s)
		msgs = s.batch()
	}
	d.turnFrom(s, msgs)
	s.start = &start{first: msgs[0], news: s.news, version: d.runs(s)}
	give := h.StartTurn
	if msgs[0].compact() {
		give = func(in []adapter.Message) error { return h.Compact(in[0]) }
	}
	d.hand(s, msgs, give)
}

// modelOfHarness is the model that a harness runs, or "". Codex is asked for its default, whose provider paddock has to
// know.
func (d *Daemon) modelOfHarness(ctx context.Context, kind harnesses.Harness, h *harness, config *corev1.Config) string {
	if model := config.GetModel(); model != "" || kind != harnesses.Codex || d.endpoints[string(kind)] == nil {
		return cmp.Or(model, h.facts.GetModel())
	}
	var facts *corev1.LiveFacts
	d.off(func() {
		ctx, cancel := context.WithTimeout(ctx, liveTimeout)
		defer cancel()
		facts, _ = h.Facts(ctx)
	})
	return facts.GetModel()
}

// barred takes the reason why nothing may run with the settings out of the refusals, because the harness has them.
func barred(refused adapter.Refused) (left adapter.Refused, why *types.TurnError) {
	left = adapter.Refused{}
	maps.Copy(left, refused)
	for path, err := range refused {
		if errors.As(err, &why) && err.Error() == why.Error() {
			delete(left, path)
		}
	}
	return left, why
}

// holds is why a setting that the harness refuses keeps it from starting a turn, or nil.
func holds(refused adapter.Refused, path string) error {
	if err := refused[path]; !errors.Is(err, types.ErrUnsupported) {
		return err
	}
	return nil
}

// refusal says why the harness cannot start a turn with the settings, or nil. runs is the model that it has.
func (d *Daemon) refusal(kind harnesses.Harness, h *harness, want *corev1.Config, runs string, refused adapter.Refused) *types.TurnError {
	fail := func(t types.ErrorType, format string, args ...any) *types.TurnError {
		return &types.TurnError{Type: t, Message: fmt.Sprintf(format, args...)}
	}
	if h.barred != nil {
		return h.barred
	}
	model, small := want.GetModel(), want.GetSmallModel()
	if errors.Is(refused["smallModel"], types.ErrUnsupported) {
		small = ""
	}
	if ep := d.endpoints[string(kind)]; ep != nil {
		if model == "" && kind == harnesses.Codex {
			if runs == "" {
				return fail(types.ErrorHarnessFailed, "could not verify the default Codex model; retry or set config.model to an available model")
			}
			model = runs
		}
		for _, name := range []string{model, small} {
			switch {
			case name == "" || slices.Contains(ep.GetProviderModels(), name):
			case want.Model == nil && name == model:
				return fail(types.ErrorModelUnavailable, "%s; or set config.model to an available model", remedy.NoProvider(name, string(kind)))
			default:
				return fail(types.ErrorModelUnavailable, "%s", remedy.NoProvider(name, string(kind)))
			}
		}
	}
	var permission []error
	for _, path := range turnSettings {
		switch why := holds(refused, path); {
		case why == nil:
		case path == "model" || path == "smallModel":
			name := map[string]string{"model": want.GetModel(), "smallModel": small}[path]
			return fail(types.ErrorModelUnavailable, "could not confirm config.%s %q; choose an available model or retry: %s", path, name, why)
		case path == "effort":
			if len(permission) == 0 {
				return fail(types.ErrorHarnessFailed, "could not verify effort %s for model %s; choose a supported config.effort or retry: %s", want.GetEffort(), cmp.Or(runs, "default"), why)
			}
		default:
			permission = append(permission, fmt.Errorf("config.%s: %w", path, why))
		}
	}
	if len(permission) > 0 {
		return fail(types.ErrorHarnessFailed, "%s", errors.Join(permission...))
	}
	return nil
}

func (d *Daemon) harnessID(h *held) string {
	id := h.id()
	if h.inherited {
		id += "-" + d.instance
	}
	if h.refused > 0 {
		id = fmt.Sprintf("%s-%d", id, h.refused+1)
	}
	return id
}

// turnFrom takes note of what a new turn is made from.
func (d *Daemon) turnFrom(s *session, msgs []*held) {
	d.workBegins(s)
	if msgs[0].compact() {
		return
	}
	s.behindCompact = map[string]bool{}
	for _, h := range s.held {
		s.behindCompact[h.id()] = !slices.Contains(msgs, h)
	}
}

// deliver gives the harness a message for the turn that runs.
func (d *Daemon) deliver(s *session) {
	d.hand(s, []*held{s.deliverable()}, func(in []adapter.Message) error { return s.h.Deliver(in[0]) })
}

// hand gives the harness messages, which stay queued until it has answered.
func (d *Daemon) hand(s *session, msgs []*held, give func([]adapter.Message) error) {
	h, caps, in, deliveries, ids := s.h, s.caps(), make([]adapter.Message, len(msgs)), make([][]string, len(msgs)), make([]string, len(msgs))
	for i, m := range msgs {
		m.given = d.harnessID(m)
		ids[i] = m.given
	}
	d.off(func() {
		for i, m := range msgs {
			in[i], deliveries[i] = d.harnessMessage(caps, ids[i], m.q.GetMessage())
		}
	})
	for i, m := range msgs {
		m.deliveries = deliveries[i]
	}
	if h.stale || s.deleted() {
		return
	}
	var err error
	d.off(func() { err = give(in) })
	if err == nil {
		return
	}
	h.ended = h.ended || errors.Is(err, adapter.ErrEnded)
	for _, id := range ids {
		d.messageAnswered(s, id, err)
	}
}

// messageAnswered takes the harness's answer to a message that it was given: a turn has it, or it waits again.
func (d *Daemon) messageAnswered(s *session, id string, err error) {
	i := slices.IndexFunc(s.held, func(m *held) bool { return m.given == id })
	if i < 0 {
		return
	}
	m, t, st := s.held[i], s.main(), s.start
	m.given = ""
	switch {
	case err == nil:
		s.held = slices.Delete(s.held, i, i+1)
		if m.compact() {
			s.behindCompact = nil
		}
		if t != nil {
			t.taken = append(t.taken, m.q)
		}
		if st != nil && t != nil {
			s.begunBy(t, m)
		}
		d.store(append(s.begins(), d.acceptedEvent(s, m, d.turnOf(s, types.MainThreadID)))...)
	case errors.Is(err, adapter.ErrTurnRunning):
	default:
		d.log.Info("daemon: the harness did not take a message; it stays queued", "session", s.id, "err", d.redact(s, err.Error()))
		if t != nil {
			t.refuses = true
		}
		ended := errors.Is(err, adapter.ErrEnded)
		if !ended {
			m.refused++
		}
		switch {
		case st == nil || t != nil:
		case ended:
			st.ended = true
		default:
			st.why = turnError(err)
		}
		if m.cancelledBy != nil {
			s.held = slices.Delete(s.held, i, i+1)
			d.store(d.cancelledEvent(s, m, m.cancelledBy))
		}
	}
	if st != nil && !s.awaits() {
		d.startOver(s)
	}
}

// begunBy says which message began the turn, when m is the first that the turn takes. The start goes into the log with it.
func (s *session) begunBy(t *openTurn, m *held) {
	for _, x := range s.held {
		if x.given != "" && m.cont == nil {
			t.cont = cmp.Or(t.cont, x.cont)
		}
	}
	t.cont = cmp.Or(m.cont, t.cont)
	if t.origin == types.OriginHarness || s.opener != nil {
		return
	}
	s.opener, t.compact = openerOf(m.q), m.compact()
	if s.begun != nil {
		s.begun.Actor, s.begun.Cause = m.actor(), &m.q.EventId
		if t.cont != nil {
			s.begun.GetData().GetSessionTurnStarted().Continues = &t.cont.turn
		}
	}
}

// startOver goes on after the last answer to a start: with the stops that came during it, and with the messages when no
// turn took one.
func (d *Daemon) startOver(s *session) {
	st, stops := s.start, s.stops
	s.start, s.stops = nil, nil
	d.store(s.begins()...)
	for _, h := range stops {
		d.stop(s, h)
	}
	if st.why != nil {
		s.tried, st.first.lost = st.news, false
	}
	switch first := st.first; {
	case s.main() != nil || !slices.Contains(s.held, first):
	case st.ended && !first.lost:
		first.lost = true
	case st.ended && d.startable(s) && !d.due(s):
		d.failStart(s, s.batch(), &corev1.HarnessError{Type: string(types.ErrorHarnessFailed), Message: "the harness changed during turn preparation; retry"})
	case st.why != nil && s.tried == s.news && d.phase == phaseRunning:
		d.staysQueued(s, first, st.why, proto.Equal(st.said, st.why))
	}
}

func (d *Daemon) staysQueued(s *session, first *held, cause *corev1.HarnessError, raised bool) {
	if proto.Equal(first.why, cause) {
		return
	}
	first.why = cause
	if raised {
		return
	}
	d.log.Warn("daemon: the input remains queued", "session", s.id, "err", d.redact(s, cause.Message))
	d.raiseError(s, types.MainThreadID, systemActor, &corev1.SessionErrorRaisedData{Type: cause.Type,
		Message: "The turn did not start. The input remains queued. " + cause.Message, HttpStatus: cause.HttpStatus})
}

// failStart is a turn that begins and fails at once.
func (d *Daemon) failStart(s *session, msgs []*held, failure *corev1.HarnessError) {
	d.turnFrom(s, msgs)
	s.start = &start{first: msgs[0], news: s.news}
	origin := string(types.OriginSystem)
	for _, m := range msgs {
		if m.given = m.id(); !m.system() {
			origin = string(types.OriginUser)
		}
	}
	d.turnStarted(s, adapter.Event{ThreadID: types.MainThreadID}, &corev1.SessionTurnStartedData{Origin: &origin})
	for _, m := range msgs {
		d.messageAnswered(s, m.given, nil)
	}
	d.failTurn(s, types.MainThreadID, failure, nil, systemActor)
}

func turnError(err error) *corev1.HarnessError {
	var typed *types.TurnError
	if errors.As(err, &typed) && checkTurnError(adapter.Failed(typed)) == nil {
		return adapter.Failed(typed)
	}
	out := &corev1.HarnessError{Type: string(types.ErrorHarnessFailed), Message: err.Error()}
	if strings.TrimSpace(out.Message) == "" {
		out.Message = "The harness gave no reason."
	}
	return out
}
