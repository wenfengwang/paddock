// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/directory"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type held struct {
	q           *linkv1.Queued
	arrived     uint64
	inherited   bool
	given       string // the id that the harness has it by, until it has answered
	refused     int
	lost        bool // a harness ended before it could begin a turn with it
	why         *corev1.HarnessError
	deliveries  []string
	cont        *continuation
	cancelledBy *linkv1.Event
	called      bool
}

type continuation struct {
	turn   string
	reason string
}

func (h *held) id() string           { return h.q.GetMessage().GetId() }
func (h *held) system() bool         { return h.q.GetMessage().GetKind() == string(types.KindSystem) }
func (h *held) stop() bool           { return h.q.GetMessage().GetKind() == string(types.KindUserStop) }
func (h *held) compact() bool        { return h.q.GetMessage().GetKind() == string(types.KindUserCompact) }
func (h *held) actor() *corev1.Actor { return h.q.GetActor() }
func (h *held) cancelQueued() bool   { return h.q.GetMessage().GetStop().GetCancelQueued() }

func (h *held) targeted() bool {
	c := h.q.GetMessage().GetStop()
	return c.ThreadId != nil || c.TaskId != nil
}

type stopInfo struct {
	actor    *corev1.Actor
	accepted string
}

type openTurn struct {
	id            string
	modelMessages map[string]string
	lastError     *corev1.HarnessError
	lastFinal     *corev1.HarnessError
	finalSaid     *corev1.HarnessError
	origin        types.Origin
	startedAt     string
	cont          *continuation
	compact       bool
	refuses       bool
	version       string
	signed        bool
	taken         []*linkv1.Queued // since the agent last said or did something in it
}

// start is a turn that the harness was asked to begin, until it has answered every message for it.
type start struct {
	first   *held
	news    uint64
	version string
	said    *corev1.HarnessError // the last error that the harness raised meanwhile without a turn
	why     *corev1.HarnessError // why it did not take the message that it refused last, when that was not for its turn
	ended   bool                 // the harness ended before it began a turn
}

// harness is an open adapter with everything that ends with it.
type harness struct {
	adapter.Adapter
	early    []adapter.Event // what it reported before it was open
	heard    int
	stopping int

	about       string
	loadsMemory bool

	version  *directory.Version
	changing bool
	barred   *types.TurnError // why nothing may run with the settings, though it has them
	refuses  bool             // the same, or a setting without which no turn may start
	waits    bool             // some settings are for the next process
	asked    int              // what was heard when it was asked last whether that would end something
	ended    bool             // it takes nothing any more, or makes room for the next one
	rested   bool             // it was closed because nothing went on in it
	stale    bool             // nothing that it reports counts any more

	facts       *corev1.LiveFacts
	work        *corev1.LiveWork
	workAsOf    *string
	reporting   bool
	reportAgain bool
}

// session is one session's state. Only its own goroutine, drive, calls the harness for a turn; whatever arrives
// meanwhile changes the state.
type session struct {
	id     string
	state  *linkv1.SessionState
	ctx    context.Context
	cancel context.CancelFunc
	h      *harness
	mask   *errorMask
	busy   bool
	wentOn time.Time // when something went on in it last

	due     bool
	untold  bool              // the log is still to be told of settings that were due
	cause   *string           // of these
	filed   *corev1.Config    // what the harness's files can hold of ours
	told    map[string]string // the refusals that the log has
	before  *harness          // the one that was closed last, if it had this conversation
	unsaved bool              // nobody knows whether the harness has written its conversation
	stored  *string           // the last event of the session in the log

	held          []*held
	known         map[string]bool
	arrivals      uint64
	behindCompact map[string]bool
	news, tried   uint64
	rev           uint64
	compared      *directory.InUse
	comparedAt    uint64
	differs       bool
	start         *start
	stops         []*held       // those that came during it
	begun         *linkv1.Event // the start of a turn, until the log gets what the harness reports next
	stop          *stopInfo
	noticed       string

	turns     map[string]*openTurn
	sides     map[string]*side
	ends      map[string]string
	refs      map[string]*corev1.MessageRef
	live      *live
	questions map[string]*pendingQuestion

	work   work
	opener *linkv1.Opener
	last   *linkv1.TurnEnd
}

func newSession(st *linkv1.SessionState) *session {
	return &session{
		id:        st.GetSessionId(),
		mask:      &errorMask{},
		state:     st,
		unsaved:   st.GetMainTurn() == nil,
		news:      1,
		known:     map[string]bool{},
		turns:     map[string]*openTurn{},
		sides:     map[string]*side{},
		ends:      map[string]string{},
		refs:      map[string]*corev1.MessageRef{},
		live:      newLive(),
		questions: map[string]*pendingQuestion{},
	}
}

func (s *session) deleted() bool { return s.ctx.Err() != nil }

// ref names a call as the log does, by the harness's own id for it. It is nil for a call that the log does not have.
func (s *session) ref(call *corev1.MessageRef) *corev1.MessageRef {
	if known := s.refs[call.GetMessageId()]; known.GetTurnId() != "" {
		return known
	}
	return nil
}

func (s *session) main() *openTurn { return s.turns[types.MainThreadID] }

func (s *session) running() bool { return s.start != nil || s.main() != nil }

// awaits says whether the harness has a message that it has not answered.
func (s *session) awaits() bool {
	return slices.ContainsFunc(s.held, func(h *held) bool { return h.given != "" })
}

func (d *Daemon) idle(s *session) bool {
	return !s.busy && !s.running() && len(s.held) == 0 && !d.due(s)
}

func (s *session) unblock() { s.news++ }

func (d *Daemon) drive(s *session) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for d.ctx.Err() == nil && !s.deleted() {
		do := d.next(s)
		if do == nil {
			d.changed.Wait()
			continue
		}
		s.busy = true
		do(d, s)
		s.busy, s.wentOn = false, d.now()
		d.stepped()
	}
	d.close(s)
}

// processRest is how long nothing goes on in a conversation before the process of its harness ends. The next message has
// another one.
const processRest = 30 * time.Minute

// next alone decides what a session does.
func (d *Daemon) next(s *session) func(*Daemon, *session) {
	h := s.h
	if h == nil || h.waits || h.stopping > 0 || !d.idle(s) || len(s.beside()) > 0 {
		s.wentOn = d.now()
	}
	switch {
	case d.phase != phaseRunning:
		return nil
	case h != nil && h.stale:
		return (*Daemon).close
	case d.awake.Sub(s.wentOn) >= processRest:
		return (*Daemon).rest
	case s.start != nil || h != nil && h.ended && s.main() != nil:
		return nil
	case d.due(s):
		return (*Daemon).apply
	case s.main() != nil:
		if s.deliverable() != nil {
			return (*Daemon).deliver
		}
		return nil
	case h != nil && h.waits && !h.ended && h.asked != h.heard && len(s.beside()) == 0:
		return (*Daemon).renew
	case s.next() == nil || h != nil && h.stopping > 0 || !d.startable(s):
		return nil
	case h != nil && d.outdated(s) && len(s.beside()) == 0:
		return (*Daemon).close
	}
	return (*Daemon).begin
}

// rest ends the process. The log is told of the next one only what is news.
func (d *Daemon) rest(s *session) {
	s.h.rested = true
	d.close(s)
}

func (s *session) next() *held {
	if len(s.held) == 0 || s.tried == s.news {
		return nil
	}
	return s.held[0]
}

func (s *session) deliverable() *held {
	t := s.main()
	if s.h == nil || t.refuses || t.compact || s.awaits() {
		return nil
	}
	first := slices.IndexFunc(s.held, (*held).compact)
	for i, h := range s.held {
		if !h.compact() && (first < 0 || i < first || !s.behindCompact[h.id()]) {
			return h
		}
	}
	return nil
}

func nextBatch(hs []*held) []*held {
	end := slices.IndexFunc(hs, (*held).compact)
	if end < 0 {
		end = len(hs)
	}
	batch := slices.Clone(hs[:end])
	for _, h := range hs[end:] {
		if h.system() {
			batch = append(batch, h)
		}
	}
	return batch
}

func (s *session) batch() []*held {
	batch := nextBatch(s.held)
	if len(batch) == 0 {
		return slices.Clone(s.held[:min(1, len(s.held))])
	}
	slices.SortStableFunc(batch, func(a, b *held) int {
		switch {
		case a.system() && !b.system():
			return -1
		case !a.system() && b.system():
			return 1
		}
		return 0
	})
	return batch
}

func (d *Daemon) queued(s *session, q *linkv1.Queued) {
	if s.known[q.GetMessage().GetId()] {
		return
	}
	h := &held{q: q}
	if h.stop() {
		s.arrives(h)
		d.stop(s, h)
		return
	}
	if mt := s.state.GetMainTurn(); h.q.GetMessage().GetSystem().GetReason() == "interrupted" && mt.GetEnd().GetOutcome() == "interrupted" {
		h.cont = &continuation{turn: mt.GetTurnId(), reason: mt.GetEnd().GetReason()}
	}
	d.hold(s, h)
}

func (s *session) arrives(h *held) {
	s.known[h.id()] = true
	s.arrivals++
	h.arrived = s.arrivals
}

func (d *Daemon) hold(s *session, h *held) {
	s.arrives(h)
	s.held = append(s.held, h)
	s.unblock()
}

func (s *session) caps() types.Capabilities {
	caps, _ := harnesses.Capabilities(s.harness())
	return caps
}

// openHarness starts a harness with a version's instructions and the settings now.
func (d *Daemon) openHarness(ctx context.Context, s *session, h *harness, l harnesses.Launch, mask *errorMask, o adapter.Options, now, last *corev1.Config) (refused adapter.Refused, err error) {
	kind, st := s.harness(), s.state
	if h.loadsMemory {
		l.Memory = d.cfg.Memory
	}
	if l.ToolServer != nil {
		mask.remember(l.ToolServer.Token)
	}
	if l.Model != nil {
		mask.remember(l.Model.Token)
	}
	l.Redact, o.SystemPrompt = d.redactor(mask), st.GetSystemPrompt()
	var a adapter.Adapter
	d.off(func() {
		if err = d.cfg.User.Do(func() error {
			if err := workDirError(st, l.WorkDir); err != nil {
				return err
			}
			return writeMemory(h.about, d.cfg.Memory, kind, now.GetEnv(), l.Home)
		}); err != nil {
			return
		}
		a, refused, err = d.cfg.Open(ctx, kind, l, o, now, last)
	})
	h.Adapter = a
	refused, h.barred = barred(refused)
	return refused, err
}

// open starts a harness with the session's settings, and has it report to the session.
func (d *Daemon) open(s *session, v *directory.Version, config *corev1.Config) (adapter.Refused, error) {
	d.dir.Tidy()
	d.applySecretEnv()
	now, kept := d.filled(s.mask, config)
	last := s.filed
	if last == nil {
		last, _ = d.filled(s.mask, cmp.Or(s.state.GetLastApplied(), &corev1.Config{}))
		last.Model = now.Model
	}
	h := &harness{version: v, about: d.about(v), loadsMemory: harnesses.LoadsMemory(s.harness(), now.GetEnv())}
	o := adapter.Options{Conversation: s.state.HarnessSessionId, Report: func(ev adapter.Event) { d.post(func() { d.report(s, h, ev) }) }}
	if s.before != nil {
		o.Before = s.before.Adapter
	}
	refused, err := d.openHarness(s.ctx, s, h, d.launch(s.state), s.mask, o, now, last)
	maps.Copy(refused, kept)
	if s.filed = filed(last, now, refused, err == nil); err == nil {
		s.h = h
		go d.lookAfter(s, h)
	}
	early := h.early
	h.early = nil
	for _, ev := range early {
		if !s.deleted() {
			d.handle(s, ev)
		}
	}
	if !errors.Is(err, types.ErrConversationLost) || o.Conversation == nil || s.deleted() {
		return refused, err
	}
	s.state.HarnessSessionId, s.before = nil, nil
	if !s.unsaved {
		d.log.Warn("daemon: the conversation is lost; opening a new one", "session", s.id, "err", err)
		d.queueNotice(s, "conversation_lost", noticeText("conversation_lost"), nil, nil)
	}
	return d.open(s, v, config)
}

func (d *Daemon) close(s *session) {
	h := s.h
	if h == nil {
		return
	}
	s.h, s.before = nil, h
	s.live.stopAll()
	if !s.deleted() && d.ctx.Err() == nil {
		for _, x := range s.beside() {
			d.killed(s, x)
		}
	}
	s.alone()
	clear(s.questions)
	s.takeBack()
	stops := s.stops
	s.stops = nil
	for _, st := range stops {
		if !s.deleted() {
			d.stop(s, st)
		}
	}
	d.off(func() {
		if err := h.Close(); err != nil {
			d.log.Warn("daemon: closing an adapter", "session", s.id, "err", err)
		}
	})
}

// takeBack has the messages wait again that the harness has not answered.
func (s *session) takeBack() {
	for _, m := range s.held {
		if m.given != "" {
			m.given = ""
			m.refused++
		}
	}
	s.start, s.begun = nil, nil
}

// report takes what a harness reports. The harness holds a lock meanwhile, so nobody calls it with d.mu held.
func (d *Daemon) report(s *session, h *harness, ev adapter.Event) {
	switch {
	case h.Adapter == nil:
		h.early = append(h.early, ev)
	case !s.deleted() && s.h == h && !h.stale && d.phase != phaseDone:
		h.heard++
		d.handle(s, ev)
	}
}

// stopTurn tells the harness beside everything else, which may take as long as the harness does not read.
func (d *Daemon) stopTurn(s *session, st *held) {
	if st.called {
		return
	}
	st.called = true
	h := s.h
	h.stopping++
	go func() {
		h.StopTurn()
		d.post(func() { h.stopping-- })
	}()
}

func (d *Daemon) acceptedEvent(s *session, h *held, turn *string) *linkv1.Event {
	return d.acceptedOn(s, h, types.MainThreadID, turn)
}

func (d *Daemon) acceptedOn(s *session, h *held, thread string, turn *string) *linkv1.Event {
	return d.event(s, &thread, turn, h.actor(), &h.q.EventId, &corev1.MessageAcceptedData{MessageId: h.id(), Deliveries: h.deliveries})
}

func (d *Daemon) cancelledEvent(s *session, h *held, cause *linkv1.Event) *linkv1.Event {
	return d.event(s, nil, nil, cause.GetActor(), &cause.Id, &corev1.MessageCancelledData{MessageId: h.id(), Reason: "stopped"})
}

// stopEvents accepts a stop, with what it cancels of the messages before it: all when it says so, and always the notice
// that would make the agent go on with the turn that it stops.
func (d *Daemon) stopEvents(s *session, h *held, thread string, turn *string) []*linkv1.Event {
	acc := d.acceptedOn(s, h, thread, turn)
	evs := []*linkv1.Event{acc}
	if h.cancelQueued() {
		s.behindCompact = nil
	}
	s.held = slices.DeleteFunc(s.held, func(x *held) bool {
		if x.arrived > h.arrived || !h.cancelQueued() && (h.targeted() || x.cont == nil) {
			return false
		}
		if x.given != "" {
			x.cancelledBy = cmp.Or(x.cancelledBy, acc)
			return false
		}
		evs = append(evs, d.cancelledEvent(s, x, acc))
		return true
	})
	return evs
}

func (d *Daemon) stop(s *session, h *held) {
	t := s.main()
	switch {
	case s.start != nil && (!h.targeted() || h.cancelQueued()):
		if s.stops = append(s.stops, h); !h.targeted() {
			d.stopTurn(s, h)
		}
		return
	case h.targeted():
		d.stopTarget(s, h)
		return
	}
	var turn *string
	if t != nil {
		turn = &t.id
	}
	evs := d.stopEvents(s, h, types.MainThreadID, turn)
	d.store(evs...)
	if t == nil || s.stop == nil {
		s.stop = &stopInfo{actor: h.actor(), accepted: evs[0].GetId()}
	}
	switch {
	case t == nil:
	case s.h == nil || s.h.stale:
		d.endTurn(s, types.MainThreadID, true, nil, s.stop.actor, &s.stop.accepted)
	default:
		d.stopTurn(s, h)
	}
}

func (d *Daemon) stopTarget(s *session, h *held) {
	c := h.q.GetMessage().GetStop()
	target := side{id: c.GetTaskId(), task: c.ThreadId == nil}
	if !target.task {
		target.id = c.GetThreadId()
	}
	key, thread, turn := target.key(), types.MainThreadID, (*string)(nil)
	x := s.sides[key]
	running := s.h != nil && x != nil && s.runs(x)
	switch {
	case target.task && x != nil:
		thread = x.thread
	case !target.task && (x != nil || s.ends[key] != ""):
		thread = target.id
	}
	if running && !target.task {
		turn = d.turnOf(s, target.id)
	}
	evs := d.stopEvents(s, h, thread, turn)
	d.store(evs...)
	if !running {
		return
	}
	info := &stopInfo{actor: h.actor(), accepted: evs[0].GetId()}
	x.stop = info
	stop := s.h.StopThread
	if target.task {
		stop = s.h.StopTask
	}
	d.bg.Go(func() {
		if err := stop(d.ctx, target.id); err != nil {
			d.log.Error("daemon: stopping a child thread or task", "session", s.id, "target", key, "err", err)
			d.post(func() {
				if x.stop == info {
					x.stop = nil
				}
			})
		}
	})
}
