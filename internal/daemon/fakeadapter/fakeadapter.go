// SPDX-License-Identifier: AGPL-3.0-only

package fakeadapter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
)

// Adapter is a harness that reports what a test has it report, and gives the test each message that it is given. Like
// a real one, it reports with its lock held, and from inside its methods too: a daemon that calls it under its own lock
// stops at once.
type Adapter struct {
	Harness   harnesses.Harness
	Launch    harnesses.Launch
	Opts      adapter.Options
	Now, Last *corev1.Config // what it was opened with

	// OnStart and OnDeliver take the messages in place of the test. nil says that a turn has them.
	OnStart   func(msgs []adapter.Message) error
	OnDeliver func(msg adapter.Message) error

	calls chan *Call

	mu          sync.Mutex
	delivers    bool
	closed      bool // or its process has ended
	gone        bool // Close has returned
	closeGate   chan struct{}
	busy        bool
	given       []*given
	inside      map[string][]adapter.Event // nil: a method was not called yet
	work        *corev1.LiveWork
	asked       int
	askErr      error
	askGate     chan struct{}
	stops       int
	stopGate    chan struct{}
	targetStops []string
	stopErr     error
	answers     []Answer

	settings
}

var _ adapter.Adapter = (*Adapter)(nil)

// Input is what the harness is given, for tests that may not import agentsdk's adapter.
type Input = adapter.Message

// given is a message that the harness has yet to answer.
type given struct {
	id    string
	taken bool // by the turn that starts next
}

// Call gave the harness messages.
type Call struct {
	Method   string
	Messages []adapter.Message
	a        *Adapter
}

func (c *Call) IDs() []string {
	var out []string
	for _, m := range c.Messages {
		out = append(out, m.GetId())
	}
	return out
}

// Return answers the messages that have no answer yet: nil says that the main turn has them, or the next one if none runs.
func (c *Call) Return(err error) { c.Answer(err, c.IDs()...) }

// Answer answers some of the messages.
func (c *Call) Answer(err error, ids ...string) {
	c.a.mu.Lock()
	defer c.a.mu.Unlock()
	c.a.answer(err, ids)
}

func (a *Adapter) answer(err error, ids []string) {
	for _, id := range ids {
		i := slices.IndexFunc(a.given, func(g *given) bool { return g.id == id })
		switch {
		case i < 0:
		case err == nil && !a.busy:
			a.given[i].taken = true
		default:
			a.given = slices.Delete(a.given, i, i+1)
			a.report(adapter.Event{ThreadID: types.MainThreadID, Data: &corev1.MessageAcceptedData{MessageId: id}, Err: err})
		}
	}
}

func (a *Adapter) unanswered(which func(*given) bool) []string {
	var out []string
	for _, g := range a.given {
		if which(g) {
			out = append(out, g.id)
		}
	}
	return out
}

func anyOf(*given) bool { return true }

var AllCaps = types.Capabilities{DeliverIntoRunningTurn: true, ChildThreads: true, HarnessTurns: true, Tasks: true}

// On is a report on a thread.
func On(thread string, data proto.Message) adapter.Event {
	return adapter.Event{ThreadID: thread, Data: data}
}

// Message is a finished message with the content that the log has for its kind. call is the harness's id of the call that
// it answers.
func Message(kind types.Kind, id, content string, call ...string) *corev1.Message {
	m := &corev1.Message{}
	if err := corejson.Unmarshal([]byte(strings.Replace(content, "{", `{"kind":"`+string(kind)+`",`, 1)), m); err != nil {
		panic(err)
	}
	if m.Id = id; len(call) > 0 {
		m.ReplyTo = adapter.Call(&call[0])
	}
	return m
}

// Text is a finished text of the model.
func Text(id, text string) *corev1.Message {
	return &corev1.Message{Id: id, Kind: string(types.KindAssistantText), Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: text}}}
}

func Finished(thread string, m *corev1.Message) adapter.Event {
	return On(thread, &corev1.MessageCreatedData{Message: m})
}

func Conversation(id string) adapter.Event {
	return On(types.MainThreadID, &corev1.SessionThreadStartedData{Kind: string(types.ThreadMain), HarnessSessionId: &id})
}

func Began(o types.Origin) adapter.Event {
	return On(types.MainThreadID, &corev1.SessionTurnStartedData{Origin: proto.String(string(o))})
}

func Over(thread string, o types.Outcome) adapter.Event {
	end := &corev1.SessionTurnEndedData{Outcome: string(o), Summary: &corev1.TurnStats{Usage: &corev1.Usage{}}}
	if o == types.OutcomeFailed {
		end.Error = &corev1.HarnessError{Type: string(types.ErrorHarnessFailed), Message: "the harness failed"}
	}
	return On(thread, end)
}

// Emit has the harness report events, with its answers where they belong: a turn's start is followed by those that it
// takes, and its end comes after all the others.
func (a *Adapter) Emit(evs ...adapter.Event) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, ev := range evs {
		main := ev.ThreadID == types.MainThreadID
		switch e := ev.Data.(type) {
		case *corev1.SessionThreadStartedData:
			a.thread(ev.ThreadID).Running = !main
		case *corev1.SessionThreadEndedData:
			a.thread(ev.ThreadID).Running = false
		case *corev1.SessionTurnStartedData:
			a.thread(ev.ThreadID).Running = true
			if main {
				a.busy = true
				a.report(ev)
				a.answer(nil, a.unanswered(func(g *given) bool { return g.taken }))
				continue
			}
		case *corev1.SessionTurnEndedData:
			a.thread(ev.ThreadID).Running = false
			if main {
				a.answer(&types.RefusedError{Reason: "the turn ended before the harness took the message"}, a.unanswered(anyOf))
				a.busy = false
			}
		case *corev1.SessionTaskStartedData:
			a.work.Tasks = append(a.work.Tasks, &corev1.LiveTask{Id: e.GetTaskId()})
		case *corev1.SessionTaskEndedData:
			a.work.Tasks = slices.DeleteFunc(a.work.Tasks, func(t *corev1.LiveTask) bool { return t.Id == e.GetTaskId() })
		}
		a.report(ev)
	}
}

func (a *Adapter) report(ev adapter.Event) {
	if !a.closed {
		a.Opts.Report(ev)
	}
}

// Inside has a method report these events the first time that it is called, in place of one that nobody needs.
func (a *Adapter) Inside(method string, evs ...adapter.Event) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inside[method] = evs
}

func (a *Adapter) from(method string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	evs := a.inside[method]
	if evs == nil {
		evs = []adapter.Event{On(types.MainThreadID, &corev1.MessageProgressData{CallId: "inside " + method, Text: "."})}
	}
	a.inside[method] = []adapter.Event{}
	for _, ev := range evs {
		a.report(ev)
	}
}

func (a *Adapter) thread(id string) *corev1.LiveThread {
	for _, th := range a.work.Threads {
		if th.Id == id {
			return th
		}
	}
	th := &corev1.LiveThread{Id: id}
	a.work.Threads = append(a.work.Threads, th)
	return th
}

func (a *Adapter) NextCall(t testing.TB) *Call {
	t.Helper()
	select {
	case c := <-a.calls:
		return c
	case <-time.After(time.Minute):
		t.Fatalf("fakeadapter: no call")
		return nil
	}
}

func (a *Adapter) NoCall(t testing.TB) {
	t.Helper()
	select {
	case c := <-a.calls:
		t.Fatalf("fakeadapter: unexpected %s %v", c.Method, c.IDs())
	default:
	}
}

func (a *Adapter) call(method string, msgs []adapter.Message) error {
	a.from(method)
	c := &Call{Method: method, Messages: slices.Clone(msgs), a: a}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return adapter.ErrEnded
	}
	for _, id := range c.IDs() {
		a.given = append(a.given, &given{id: id})
	}
	a.calls <- c
	return nil
}

func (a *Adapter) StartTurn(msgs []adapter.Message) error {
	if a.OnStart == nil {
		return a.call("StartTurn", msgs)
	}
	a.mu.Lock()
	for _, m := range msgs {
		a.given = append(a.given, &given{id: m.GetId(), taken: true})
	}
	a.mu.Unlock()
	return a.OnStart(msgs)
}

func (a *Adapter) Compact(msg adapter.Message) error {
	return a.call("Compact", []adapter.Message{msg})
}

func (a *Adapter) Deliver(msg adapter.Message) error {
	if !a.delivers {
		return &types.RefusedError{Reason: "it takes nothing into a turn that runs"}
	}
	if a.OnDeliver == nil {
		return a.call("Deliver", []adapter.Message{msg})
	}
	err := a.OnDeliver(msg)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.report(adapter.Event{ThreadID: types.MainThreadID, Data: &corev1.MessageAcceptedData{MessageId: msg.GetId()}, Err: err})
	return nil
}

func (a *Adapter) StopTurn() {
	a.from("StopTurn")
	a.mu.Lock()
	gate := a.stopGate
	a.mu.Unlock()
	if gate != nil {
		<-gate
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stops++
}

func (a *Adapter) Stops() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stops
}

func (a *Adapter) SetStopGate(g chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopGate = g
}

func (a *Adapter) StopThread(_ context.Context, id string) error { return a.stopTarget("thread:" + id) }
func (a *Adapter) StopTask(_ context.Context, id string) error   { return a.stopTarget("task:" + id) }

func (a *Adapter) stopTarget(target string) error {
	kind, _, _ := strings.Cut(target, ":")
	a.from("stop a " + kind)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.targetStops = append(a.targetStops, target)
	return a.stopErr
}

func (a *Adapter) TargetStops() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.targetStops)
}

func (a *Adapter) FailStops(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopErr = err
}

type Answer struct {
	RequestID string
	Answers   map[string]*corev1.QuestionAnswer
}

// JSON is the answers as the log writes them.
func (a Answer) JSON() string {
	out := map[string]json.RawMessage{}
	for id, answer := range a.Answers {
		out[id], _ = corejson.Marshal(answer)
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func (a *Adapter) AnswerQuestion(_ context.Context, requestID string, answers map[string]*corev1.QuestionAnswer) error {
	a.from("AnswerQuestion")
	a.mu.Lock()
	defer a.mu.Unlock()
	a.answers = append(a.answers, Answer{RequestID: requestID, Answers: answers})
	return nil
}

func (a *Adapter) Answers() []Answer {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.answers)
}

func (a *Adapter) Idle() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	child := func(t *corev1.LiveThread) bool { return t.Id != types.MainThreadID && t.Running }
	return !a.busy && len(a.given) == 0 && len(a.work.Tasks) == 0 && !slices.ContainsFunc(a.work.Threads, child)
}

func (a *Adapter) Work(context.Context) (*corev1.LiveWork, error) {
	a.from("Work")
	a.mu.Lock()
	a.asked++
	gate := a.askGate
	a.mu.Unlock()
	if gate != nil {
		<-gate
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.askErr != nil {
		return nil, a.askErr
	}
	return proto.CloneOf(a.work), nil
}

// Works has the harness say this of its work in place of what it has reported, and returns what it said until then.
func (a *Adapter) Works(w *corev1.LiveWork) *corev1.LiveWork {
	a.mu.Lock()
	defer a.mu.Unlock()
	was := a.work
	a.work = w
	return was
}

// Asked says how often the harness was asked what runs.
func (a *Adapter) Asked() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.asked
}

// FailWork has the harness not say what runs.
func (a *Adapter) FailWork(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.askErr = err
}

func (a *Adapter) SetWorkGate(g chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.askGate = g
}

func (a *Adapter) Close() error {
	a.from("Close")
	a.mu.Lock()
	gate := a.closeGate
	a.mu.Unlock()
	if gate != nil {
		gate <- struct{}{}
		<-gate
	}
	a.End()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gone = true
	return nil
}

// SetCloseGate has Close say that it runs, and then wait.
func (a *Adapter) SetCloseGate(g chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closeGate = g
}

func (a *Adapter) isGone() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gone
}

// End has the harness's process end by itself while no turn runs.
func (a *Adapter) End() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.answer(adapter.ErrEnded, a.unanswered(anyOf))
	a.closed = true
}

func (a *Adapter) Closed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

type Opener struct {
	mu      sync.Mutex
	Caps    types.Capabilities
	OnOpen  func(*Adapter)
	OnProbe func(*Adapter) error
	results []error
	opened  []*Adapter
	probes  []*Adapter
	ch      chan *Adapter
	trials  chan *Adapter
	Gate    chan struct{}
	Started chan struct{}
}

func NewOpener(caps types.Capabilities) *Opener {
	return &Opener{Caps: caps, ch: make(chan *Adapter, 64), trials: make(chan *Adapter, 64), Started: make(chan struct{}, 64)}
}

func (o *Opener) FailNext(errs ...error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.results = append(o.results, errs...)
}

func newAdapter(h harnesses.Harness, l harnesses.Launch, opts adapter.Options, now, last *corev1.Config) *Adapter {
	return &Adapter{Harness: h, Launch: l, Opts: opts, Now: proto.CloneOf(now), Last: proto.CloneOf(last),
		calls: make(chan *Call, 64), inside: map[string][]adapter.Event{}, work: &corev1.LiveWork{}, settings: newSettings()}
}

func (o *Opener) Open(_ context.Context, h harnesses.Harness, l harnesses.Launch, opts adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error) {
	a := newAdapter(h, l, opts, now, last)
	a.delivers = o.Caps.DeliverIntoRunningTurn
	if opts.Probe {
		return o.openProbe(a)
	}
	o.mu.Lock()
	gate := o.Gate
	o.mu.Unlock()
	select {
	case o.Started <- struct{}{}:
	default:
	}
	if gate != nil {
		<-gate
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if slices.ContainsFunc(o.opened, func(was *Adapter) bool { return was.Launch.Home == l.Home && !was.isGone() }) {
		panic("a harness is opened before the one before it has closed: " + l.Home)
	}
	if len(o.results) > 0 {
		err := o.results[0]
		o.results = o.results[1:]
		if err != nil {
			return nil, nil, err
		}
	}
	if o.OnOpen != nil {
		o.OnOpen(a)
	}
	refused := a.start()
	if strings.HasPrefix(filepath.Base(l.Home), ".trial") {
		o.trials <- a
		return a, refused, nil
	}
	o.opened = append(o.opened, a)
	o.ch <- a
	return a, refused, nil
}

func (o *Opener) openProbe(a *Adapter) (adapter.Adapter, adapter.Refused, error) {
	o.mu.Lock()
	on := o.OnProbe
	o.probes = append(o.probes, a)
	o.mu.Unlock()
	if on != nil {
		if err := on(a); err != nil {
			return nil, nil, err
		}
	}
	return a, a.start(), nil
}

func (o *Opener) SetOnProbe(f func(*Adapter) error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.OnProbe = f
}

func (o *Opener) Probes() []*Adapter {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.probes)
}

func (o *Opener) SetGate(g chan struct{}) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.Gate = g
}

func (o *Opener) Next(t testing.TB) *Adapter {
	t.Helper()
	return next(t, o.ch)
}

// NextTrial is the next harness that asks for a word outside of the conversations.
func (o *Opener) NextTrial(t testing.TB) *Adapter {
	t.Helper()
	return next(t, o.trials)
}

func next(t testing.TB, opened chan *Adapter) *Adapter {
	t.Helper()
	select {
	case a := <-opened:
		return a
	case <-time.After(time.Minute):
		t.Fatalf("fakeadapter: no adapter opened")
		return nil
	}
}

func (o *Opener) Opened() []*Adapter {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.opened)
}

var ErrBoom = errors.New("fakeadapter: boom")

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

// memoryFiles is the harness's own memory file, when it is there.
func (a *Adapter) memoryFiles() *corev1.MemoryFileList {
	out := &corev1.MemoryFileList{}
	name, err := harnesses.MemoryFile(a.Harness)
	if p := filepath.Join(a.Launch.Home, cmp.Or(name, ".")); err == nil && fileExists(p) {
		out.Values = append(out.Values, &corev1.MemoryFile{Path: p})
	}
	return out
}
