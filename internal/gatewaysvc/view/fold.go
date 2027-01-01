// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	viewv1 "github.com/wenfengwang/paddock/internal/proto/paddock/view/v1"
)

type ChangeKind string

const (
	ChangeThread  ChangeKind = "thread"
	ChangeTurn    ChangeKind = "turn"
	ChangeItem    ChangeKind = "item"
	ChangeDelta   ChangeKind = "delta"
	ChangeTask    ChangeKind = "task"
	ChangeMarker  ChangeKind = "marker"
	ChangeSession ChangeKind = "session"
)

// Version is the form of the stored rows and what the fold makes of an event.
// It changes with either: rows of another version are folded anew from the log.
const Version = 5

type Change struct {
	Kind   ChangeKind
	ID     string
	TurnID string
	Append string
	Live   bool
	seq    int64
}

type key struct {
	kind ChangeKind
	id   string
}

// Row is a stored object with a life of its own: the session, a thread, a turn,
// a task, an input or a question. What is said once, such as a text or a tool
// call, has no row of its own: it is folded from the log when it is read.
// Parent is a turn's thread or the turn of an input or a question, Start the
// event that began the object, Seq the one that changed it last, and Open says
// that any event can still change it. A session's Parent is its agent, its
// Start the version of the fold.
type Row struct {
	Kind   ChangeKind
	ID     string
	Parent string
	Start  int64
	Seq    int64
	Open   bool
	Data   []byte
}

// Source is where a fold finds what it does not hold. Row gives one object,
// Rows the newest objects that began in [from, before), Shown the events of
// some types in whole turns, Between the events in (after, upTo] that show
// something. A source that fails keeps the error for its caller.
type Source interface {
	Row(kind ChangeKind, id string) (Row, bool)
	Rows(kind ChangeKind, parents []string, from, before int64, limit int) []Row
	Shown(types, turns []string, upTo int64) []*corev1.Event
	Between(after, upTo int64, loose bool, limit int) []*corev1.Event
	Err() error
}

// Fold is a session's view. Record folds an event into its state, which is
// stored with every append; Apply also folds what the event shows. A whole
// fold holds every object, and one without a source also what they show.
type Fold struct {
	sessionID string
	src       Source
	whole     bool
	err       error
	rec       *viewv1.Session
	head      int64
	at        int64

	objects map[key]object
	open    map[key]object
	seq     map[key]int64
	dirty   map[key]bool
	changes []Change

	loose   map[string]*publicv1.Item
	markers map[string]*publicv1.Marker
	liveSeq uint64
	beside  Beside
}

// object is what the fold holds of a row. row gives what is stored of it, and
// the row but for the event that changed it last, which f.seq has.
type object interface {
	row() (proto.Message, Row)
}

// work is an object that goes on for a while: a thread, a turn or a task.
type work interface {
	object
	state() string
	set(state string, reason *string, end *publicv1.Stamp)
}

type thread struct {
	*viewv1.Thread
	pb *publicv1.Thread
}

// What a turn's events show is there once somebody reads it: items is nil
// until the turn is read, and pb.Results until its head is, which has the
// stops of its model messages too.
type turn struct {
	*viewv1.Turn
	pb    *publicv1.Turn
	items map[string]*publicv1.Item
}

type task struct {
	pb    *publicv1.Task
	first int64
}

// kept is an item that a later event changes: an input or a question. It is
// open while the input is queued, or while the question's turn goes on.
type kept struct {
	pb   *publicv1.Item
	open bool
}

func (th *thread) row() (proto.Message, Row) {
	r := Row{Kind: ChangeThread, ID: th.pb.Id, Start: seqOf(th.pb.Position), Open: open(th.pb.State)}
	if th.pb.Kind == "main" {
		r.Parent, r.Open = mainThreadID, true
	}
	return th.Thread, r
}

func (t *turn) row() (proto.Message, Row) {
	return t.Turn, Row{Kind: ChangeTurn, ID: t.pb.Id, Parent: t.pb.ThreadId, Start: seqOf(t.pb.Position), Open: open(t.pb.State)}
}

func (tk *task) row() (proto.Message, Row) {
	return tk.pb, Row{Kind: ChangeTask, ID: tk.pb.Id, Start: tk.first, Open: open(tk.pb.State)}
}

func (x *kept) row() (proto.Message, Row) {
	return x.pb, Row{Kind: ChangeItem, ID: x.pb.Id, Parent: x.pb.GetTurnId(), Start: seqOf(x.pb.Position), Open: x.open}
}

func (th *thread) state() string { return th.pb.State }

func (t *turn) state() string { return t.pb.State }

func (tk *task) state() string { return tk.pb.State }

func (th *thread) set(state string, reason *string, end *publicv1.Stamp) {
	th.pb.State, th.pb.Reason, th.pb.EndedAt, th.pb.OpenTurnId = state, reason, end, nil
}

func (t *turn) set(state string, reason *string, end *publicv1.Stamp) {
	t.pb.State, t.pb.Reason, t.pb.EndedAt = state, reason, end
}

func (tk *task) set(state string, reason *string, end *publicv1.Stamp) {
	tk.pb.State, tk.pb.Reason, tk.pb.EndedAt = state, reason, end
}

func New(sessionID string) *Fold { return Open(sessionID, nil) }

func Open(sessionID string, src Source) *Fold {
	return &Fold{sessionID: sessionID, src: src, whole: true, objects: map[key]object{}, open: map[key]object{}, seq: map[key]int64{},
		dirty: map[key]bool{}, loose: map[string]*publicv1.Item{}, markers: map[string]*publicv1.Marker{}}
}

func Load(sessionID string, rows []Row, src Source) (*Fold, error) {
	f := Open(sessionID, src)
	f.whole = false
	f.add(rows)
	if f.err == nil && f.rec == nil {
		f.err = fmt.Errorf("view: the session %s has no state", sessionID)
	}
	return f, f.err
}

func (f *Fold) Err() error {
	if f.err == nil && f.src != nil {
		return f.src.Err()
	}
	return f.err
}

func (f *Fold) Head() int64 { return f.head }

func (f *Fold) Source() Source { return f.src }

func (f *Fold) Bind(src Source) { f.src = src }

func (f *Fold) add(rows []Row) {
	for _, r := range rows {
		k := key{r.Kind, r.ID}
		if f.objects[k] != nil {
			continue
		}
		if r.Kind == ChangeSession && r.Start != Version {
			f.err = fmt.Errorf("view: the state of %s is of version %d", r.ID, r.Start)
			return
		}
		m := stored[r.Kind].ProtoReflect().New().Interface()
		if err := proto.Unmarshal(r.Data, m); err != nil {
			f.err = fmt.Errorf("view: decode the %s %s: %w", r.Kind, r.ID, err)
			return
		}
		f.seq[k] = r.Seq
		switch m := m.(type) {
		case *viewv1.Session:
			f.rec, f.head = m, r.Seq
		case *viewv1.Thread:
			f.objects[k] = &thread{m, m.Thread}
		case *viewv1.Turn:
			f.objects[k] = &turn{Turn: m, pb: m.Turn}
		case *publicv1.Task:
			f.objects[k] = &task{m, r.Start}
		case *publicv1.Item:
			f.objects[k] = &kept{m, r.Open}
		}
		if o := f.objects[k]; r.Open && o != nil {
			f.open[k] = o
		}
	}
}

func held[T object](f *Fold, kind ChangeKind, id string) T {
	x, _ := f.objects[key{kind, id}].(T)
	return x
}

func get[T object](f *Fold, kind ChangeKind, id string) T {
	if f.objects[key{kind, id}] == nil && !f.whole && id != "" {
		if r, ok := f.src.Row(kind, id); ok {
			f.add([]Row{r})
		}
	}
	return held[T](f, kind, id)
}

func (f *Fold) thread(id string) *thread {
	return get[*thread](f, ChangeThread, cmp.Or(id, mainThreadID))
}

func (f *Fold) turn(id string) *turn { return get[*turn](f, ChangeTurn, id) }

// loaded is a turn that the fold need not read.
func (f *Fold) loaded(id string) *turn { return held[*turn](f, ChangeTurn, id) }

func (f *Fold) task(id string) *task { return get[*task](f, ChangeTask, id) }

func (f *Fold) kept(id string) *kept { return held[*kept](f, ChangeItem, id) }

// all gives those of some objects that are of a type and whose rows a caller wants, in the order they began.
func all[T object](objects map[key]object, wanted func(Row) bool) (out []T) {
	for _, o := range objects {
		if x, ok := o.(T); ok {
			if _, r := o.row(); wanted(r) {
				out = append(out, x)
			}
		}
	}
	slices.SortFunc(out, func(a, b T) int {
		_, x := a.row()
		_, y := b.row()
		return cmp.Or(cmp.Compare(x.Start, y.Start), cmp.Compare(x.ID, y.ID))
	})
	return out
}

func every(Row) bool { return true }

func child(r Row) bool { return r.Parent == "" }

// children are the child threads and the tasks that go on.
func (f *Fold) children() []work { return all[work](f.open, child) }

func (f *Fold) Take() ([]Row, error) {
	if t := f.loaded(f.rec.Summary.GetLastTurn().GetId()); t != nil {
		f.rec.Summary.LastTurn = lastTurn(t)
	}
	f.dirty[key{ChangeSession, f.sessionID}] = true
	var out []Row
	for k := range f.dirty {
		m, r := proto.Message(f.rec), Row{Kind: ChangeSession, ID: f.sessionID, Start: Version, Seq: f.head, Open: !f.rec.Deleted}
		if o := f.objects[k]; o != nil {
			m, r = o.row()
			r.Seq = f.seq[k]
		}
		var err error
		if r.Data, err = binary.Marshal(m); err != nil {
			return nil, fmt.Errorf("view: encode the %s %s: %w", k.kind, k.id, err)
		}
		out = append(out, r)
	}
	clear(f.dirty)
	f.changes = nil
	return out, f.Err()
}

var binary = proto.MarshalOptions{Deterministic: true}

var stored = map[ChangeKind]proto.Message{ChangeSession: &viewv1.Session{}, ChangeThread: &viewv1.Thread{}, ChangeTurn: &viewv1.Turn{},
	ChangeTask: &publicv1.Task{}, ChangeItem: &publicv1.Item{}}

// A position (view.proto) is a stable core contract: opaque to clients, and
// ordered as strings within one session. It is the seq of the event that
// recorded the fact. A "." suffix sorts after the bare position and before
// the next one: a fact not recorded yet sits so after the latest recorded
// one, and an input refused when its session is deleted right before the
// deletion.
func encodePosition(n int64) string { return fmt.Sprintf("%010d", n) }

func encodeLivePosition(n int64, k uint64) string { return fmt.Sprintf("%010d.%06d", n, k) }

func seqOf(p *publicv1.Position) int64 {
	v := p.GetValue()
	for i, r := range v {
		if r < '0' || r > '9' {
			v = v[:i]
			break
		}
	}
	n, _ := strconv.ParseInt(v, 10, 64)
	return n
}

func pos(s string) *publicv1.Position { return &publicv1.Position{Value: s} }

func (f *Fold) here() *publicv1.Position { return pos(encodePosition(f.at)) }

func clone[T proto.Message](m T) T { return proto.Clone(m).(T) }

func isLive(e *corev1.Event) bool {
	return e.GetType() == "message.partial" || e.GetType() == "message.progress"
}

func stampOf(e *corev1.Event) *publicv1.Stamp {
	st := &publicv1.Stamp{}
	if e.GetOccurredAt() != "" {
		st.OccurredAt = proto.String(e.GetOccurredAt())
	}
	if !isLive(e) && e.GetRecordedAt() != "" {
		st.RecordedAt = proto.String(e.GetRecordedAt())
	}
	return st
}

// change is what an event did to an object. An item is told with its turn.
func (r Row) change(seq int64) Change {
	c := Change{Kind: r.Kind, ID: r.ID, seq: seq}
	if r.Kind == ChangeItem {
		c.TurnID = r.Parent
	}
	return c
}

// hold has the fold hold an object as an event leaves it. The thread of an open turn has its state.
func (f *Fold) hold(o object) {
	_, r := o.row()
	k := key{r.Kind, r.ID}
	f.objects[k], f.open[k] = o, o
	if !r.Open {
		delete(f.open, k)
	}
	f.note(r.change(f.at))
	if t, ok := o.(*turn); ok {
		f.follow(t)
	}
}

func (f *Fold) note(c Change) {
	f.changes = append(f.changes, c)
	if k := (key{c.Kind, c.ID}); !c.Live && f.objects[k] != nil {
		f.seq[k], f.dirty[k] = c.seq, true
	}
}

func (f *Fold) flush(after int64) []Change {
	out := make([]Change, 0, len(f.changes))
	seen := map[[3]string]int{}
	for _, c := range f.changes {
		if !c.Live && c.seq <= after {
			continue
		}
		c.seq = 0
		if c.Kind == ChangeDelta {
			out = append(out, c)
			continue
		}
		k := [3]string{string(c.Kind), c.ID, c.TurnID}
		if i, ok := seen[k]; ok {
			out[i].Live = out[i].Live && c.Live
			continue
		}
		seen[k] = len(out)
		out = append(out, c)
	}
	f.changes = nil
	return out
}

// Place is the turn that an event shows something in, "" for none.
func Place(e *corev1.Event) string {
	d := e.GetData()
	switch {
	case markers[e.GetType()] || d.GetSessionThreadStarted().GetKind() == "main":
		return ""
	case d.GetMessageCreated() != nil:
		return cmp.Or(d.GetMessageCreated().GetMessage().GetReplyTo().GetTurnId(), e.GetTurnId())
	case d.GetSessionThreadStarted() != nil:
		return cmp.Or(d.GetSessionThreadStarted().GetSpawnedBy().GetTurnId(), e.GetTurnId())
	case d.GetSessionTurnStarted() != nil:
		return cmp.Or(d.GetSessionTurnStarted().GetVia().GetTurnId(), e.GetTurnId())
	}
	return e.GetTurnId()
}

// markers are the types of the events that a view shows beside the conversation. Those of the agent are part of the state of
// every session, as are the sleeps and the wakes of its sandbox.
var markers = map[string]bool{
	"agent.sandbox.lost":        true,
	"agent.sandbox.recreated":   true,
	"agent.sandbox.rolled_back": true,
	"agent.sandbox.rebooted":    true,
	"agent.sandbox.failed":      true,
	"agent.daemon.upgraded":     true,
	"agent.commit.accepted":     true,
	"agent.commit.rolled_back":  true,
	"agent.metadata.updated":    true,
	"session.config.updated":    true,
	"session.config.applied":    true,
	"session.harness.changed":   true,
	"session.metadata.updated":  true,
}

var sleeps = []string{"agent.sandbox.slept", "agent.sandbox.woke"}

func AgentLevel(eventType string) bool {
	return markers[eventType] && strings.HasPrefix(eventType, "agent.") || slices.Contains(sleeps, eventType)
}

func AgentLevelTypes() []string {
	return append(slices.DeleteFunc(slices.Sorted(maps.Keys(markers)), func(t string) bool { return !AgentLevel(t) }), sleeps...)
}

var headTypes = []string{"session.run.ended", "session.model_message.stopped"}

func ShownTypes() []string {
	return slices.Concat([]string{"message.created", "session.thread.started", "session.turn.started", "session.context.compacted", "session.error.raised",
		"session.harness.emitted", "session.task.started"}, slices.Sorted(maps.Keys(markers)), headTypes)
}

func Activity(eventType string) bool {
	switch eventType {
	case "session.metadata.updated", "session.thread.killed", "session.task.killed":
		return false
	}
	return true
}

func (f *Fold) wants(e *corev1.Event) bool {
	switch {
	case isLive(e):
		return false
	case f.rec == nil:
		return e.GetType() == "session.lifecycle.created" && e.GetSessionId() == f.sessionID
	case e.SessionId != nil:
		return e.GetSessionId() == f.sessionID
	}
	return AgentLevel(e.GetType()) && !f.rec.Deleted
}

func (f *Fold) Apply(e *corev1.Event) []Change {
	if isLive(e) {
		f.at = 0
		if f.rec != nil && e.GetSessionId() == f.sessionID {
			if t := f.turn(e.GetTurnId()); t != nil {
				f.show([]*turn{t})
				f.changes = nil
				f.stream(e, t)
			}
		}
		return f.flush(0)
	}
	if !f.wants(e) {
		return nil
	}
	f.Record(e)
	f.fill([]*corev1.Event{e})
	return f.flush(0)
}

func threadIDOf(e *corev1.Event) string { return cmp.Or(e.GetThreadId(), mainThreadID) }

// open says that a thread, a turn or a task may run, ended that an event ended it. One that is killed is neither.
func open(state string) bool { return state == stateRunning || state == stateUnknown }

func ended(state string) bool {
	return state == "completed" || state == "failed" || state == "stopped" || state == "interrupted"
}
