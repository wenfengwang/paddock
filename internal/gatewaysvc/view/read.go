// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"cmp"
	"slices"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

type Page struct {
	Turns   []*publicv1.Turn
	Items   []*publicv1.Item
	Markers []*publicv1.Marker
	Threads []*publicv1.Thread
	Tasks   []*publicv1.Task
	Earlier int64
}

const (
	defaultTurns = 20
	maxTurns     = 50
	PageBudget   = 1 << 20
)

func clampLimit(n int) int {
	if n <= 0 {
		return defaultTurns
	}
	if n > maxTurns {
		return maxTurns
	}
	return n
}

func (f *Fold) read(kind ChangeKind, parents []string, from, before int64, limit int) {
	if !f.whole {
		f.add(f.src.Rows(kind, parents, from, before, limit))
	}
}

func (f *Fold) between(after, upTo int64, loose bool, limit int) []*corev1.Event {
	created := seqOf(f.thread(mainThreadID).pb.Position)
	return f.src.Between(max(after, created), upTo, loose, limit)
}

var top = []string{""}

func (f *Fold) wholeTurns(ts []*turn) []*publicv1.Turn {
	f.show(ts)
	out := make([]*publicv1.Turn, len(ts))
	for i, t := range ts {
		out[i] = f.showTurn(t)
		out[i].Items = f.shown(t.items, t.pb.Id)
	}
	return out
}

func (f *Fold) shown(items map[string]*publicv1.Item, turn string) []*publicv1.Item {
	out := make([]*publicv1.Item, 0, len(items))
	for _, it := range items {
		out = append(out, clone(it))
	}
	for _, k := range all[*kept](f.objects, func(r Row) bool { return r.Parent == turn }) {
		if k.pb.State != stateQueued {
			out = append(out, clone(k.pb))
		}
	}
	slices.SortFunc(out, byPosition)
	return out
}

func withinBudget(turns []*publicv1.Turn) []*publicv1.Turn {
	size := 0
	for i := len(turns) - 1; i >= 0; i-- {
		size += proto.Size(turns[i])
		if size > PageBudget && i < len(turns)-1 {
			return turns[i+1:]
		}
	}
	return turns
}

// History gives a page of a thread: its latest turns that began before an
// event, each whole, and what happened between them. Earlier is the event
// before which the next page ends, 0 when there is none.
func (f *Fold) History(threadID string, before int64, limit int) (Page, bool) {
	th := f.thread(threadID)
	if th == nil {
		return Page{}, false
	}
	n := clampLimit(limit)
	f.read(ChangeTurn, []string{th.pb.Id}, 0, before, n)
	list := all[*turn](f.objects, func(r Row) bool { return r.Parent == th.pb.Id && (before == 0 || r.Start < before) })
	list = list[max(0, len(list)-n):]
	page := Page{Turns: withinBudget(f.wholeTurns(list)), Items: []*publicv1.Item{}, Markers: []*publicv1.Marker{},
		Threads: []*publicv1.Thread{}, Tasks: []*publicv1.Task{}}
	if len(page.Turns) > 0 && page.Turns[0].Index > 1 {
		page.Earlier = seqOf(page.Turns[0].Position)
	}
	in := func(seq int64) bool { return seq >= page.Earlier && (before == 0 || seq < before) }
	if f.src != nil {
		upTo := f.head
		if before > 0 {
			upTo = before - 1
		}
		f.read(ChangeItem, top, page.Earlier, before, 0)
		f.fill(f.between(page.Earlier-1, upTo, true, 0))
	}
	f.changes = nil
	for _, it := range f.shown(f.loose, "") {
		if it.ThreadId == th.pb.Id && in(seqOf(it.Position)) {
			page.Items = append(page.Items, it)
		}
	}
	if th.pb.Kind != "main" {
		return page, true
	}
	for _, m := range f.markers {
		if in(seqOf(m.Position)) {
			page.Markers = append(page.Markers, clone(m))
		}
	}
	slices.SortFunc(page.Markers, func(a, b *publicv1.Marker) int { return cmp.Compare(a.Position.Value, b.Position.Value) })
	f.read(ChangeThread, top, page.Earlier, before, 0)
	f.read(ChangeTask, top, page.Earlier, before, 0)
	began := func(r Row) bool { return in(r.Start) }
	page.Threads, page.Tasks = among(f, began, f.showThread), among(f, began, f.showTask)
	return page, true
}

func (f *Fold) Snapshot(turns int) (snap *publicv1.SessionSnapshot, earlier int64) {
	if f.rec == nil {
		return nil, 0
	}
	page, _ := f.History(mainThreadID, 0, turns)
	snap = &publicv1.SessionSnapshot{Id: f.sessionID, Deleted: f.rec.Deleted, Summary: f.Summary(), Queue: f.Queue(),
		Turns: page.Turns, Items: page.Items, Markers: page.Markers, Live: f.beside.Live}
	in := func(r Row) bool { return r.Open || r.Start >= page.Earlier }
	main := []*publicv1.Thread{f.showThread(f.thread(mainThreadID))}
	snap.Threads, snap.Tasks = append(main, among(f, in, f.showThread)...), among(f, in, f.showTask)
	return snap, page.Earlier
}

func each[T, P any](list []T, show func(T) P) []P {
	out := make([]P, len(list))
	for i, x := range list {
		out[i] = show(x)
	}
	return out
}

// among shows the child threads or the tasks whose rows a caller wants.
func among[T object, P any](f *Fold, wanted func(Row) bool, show func(T) P) []P {
	return each(all[T](f.objects, func(r Row) bool { return child(r) && wanted(r) }), show)
}

// newest shows the newest child threads or tasks that began before an event, 0 for all, and gives the event before which the
// next page ends, 0 for none.
func newest[T object, P any](f *Fold, kind ChangeKind, before int64, limit int, show func(T) P) (page []P, next int64) {
	f.read(kind, top, 0, before, limit+1)
	list := all[T](f.objects, func(r Row) bool { return child(r) && (before == 0 || r.Start < before) })
	if len(list) > limit {
		list = list[len(list)-limit:]
		_, first := list[0].row()
		next = first.Start
	}
	slices.Reverse(list)
	return each(list, show), next
}

func (f *Fold) ThreadList(before int64, limit int) ([]*publicv1.Thread, int64) {
	return newest(f, ChangeThread, before, limit, f.showThread)
}

func (f *Fold) TaskList(before int64, limit int) ([]*publicv1.Task, int64) {
	return newest(f, ChangeTask, before, limit, f.showTask)
}

func (f *Fold) Queue() []*publicv1.Item {
	return each(f.waiting(stateQueued), func(in *kept) *publicv1.Item { return clone(in.pb) })
}

func (f *Fold) Turn(id string) (*publicv1.Turn, bool) {
	t := f.turn(id)
	if t == nil {
		return nil, false
	}
	whole := f.wholeTurns([]*turn{t})[0]
	f.changes = nil
	return whole, true
}

func (f *Fold) TurnStatus(id string) (threadID string, running bool) {
	t := f.turn(id)
	if t == nil {
		return "", false
	}
	return t.pb.ThreadId, open(t.pb.State)
}

func (f *Fold) TurnHead(id string) (*publicv1.Turn, bool) {
	t := f.turn(id)
	if t == nil {
		return nil, false
	}
	f.heads([]*turn{t})
	f.changes = nil
	return f.showTurn(t), true
}

func (f *Fold) Thread(id string) (*publicv1.Thread, bool) {
	th := f.thread(id)
	if th == nil {
		return nil, false
	}
	return f.showThread(th), true
}

func (f *Fold) Task(id string) (*publicv1.Task, bool) {
	tk := f.task(id)
	if tk == nil {
		return nil, false
	}
	return f.showTask(tk), true
}

func (f *Fold) Item(inTurn, id string) (*publicv1.Item, bool) {
	if k := f.kept(id); k != nil {
		return clone(k.pb), true
	}
	items := f.loose
	if t := f.loaded(inTurn); t != nil {
		items = t.items
	}
	it, ok := items[id]
	return clone(it), ok
}

func (f *Fold) Marker(id string) (*publicv1.Marker, bool) {
	m, ok := f.markers[id]
	return clone(m), ok
}

func lastTurn(t *turn) *publicv1.SessionLastTurn {
	return &publicv1.SessionLastTurn{Id: t.pb.Id, State: t.pb.State, Reason: t.pb.Reason, StartedAt: t.pb.StartedAt, EndedAt: t.pb.EndedAt}
}

func (f *Fold) Summary() *publicv1.SessionSummary {
	if f.rec == nil {
		return nil
	}
	s := clone(f.rec.Summary)
	if t := f.loaded(s.GetLastTurn().GetId()); t != nil {
		s.LastTurn = clone(lastTurn(t))
		s.LastTurn.State, s.LastTurn.Reason = f.state(t.pb.State, t.pb.Reason)
	}
	s.Queued, s.Running = int64(len(f.waiting(stateQueued))), open(f.thread(mainThreadID).pb.State)
	for _, q := range f.waiting(statePending) {
		s.PendingQuestions = append(s.PendingQuestions, &publicv1.PendingQuestion{Id: q.pb.Id, ThreadId: q.pb.ThreadId, TurnId: q.pb.GetTurnId(),
			Questions: clone(q.pb.Data.GetSessionQuestionAsked()).GetQuestions()})
	}
	running := map[line]int64{}
	for _, w := range f.children() {
		if w.state() == stateRunning {
			running[lineOf(w)]++
		}
	}
	for _, w := range s.Background {
		if n := running[line{w.Kind, w.Direct}]; n == 0 || !f.away() {
			w.Running = &n
		}
	}
	return s
}

// background is the order that a summary has its lines in.
var background = []string{"subagent", "workflow", "workflow_agent", "shell", "monitor", "other"}

func Untold(lastActivityAt string) *publicv1.SessionSummary {
	s := &publicv1.SessionSummary{LastActivityAt: lastActivityAt}
	for _, kind := range background {
		s.Background = append(s.Background, &publicv1.BackgroundWork{Kind: kind, Direct: true})
	}
	return s
}

type line struct {
	kind   string
	direct bool
}

func lineOf(w work) line {
	if tk, ok := w.(*task); ok {
		return line{tk.pb.Kind, true}
	}
	th := w.(*thread).pb
	return line{th.Kind, th.GetParentThreadId() == mainThreadID}
}

func byKind(a, b *publicv1.BackgroundWork) int {
	rank := func(w *publicv1.BackgroundWork) int {
		n := slices.Index(background, w.Kind)
		if n < 0 {
			n = len(background)
		}
		if n *= 2; !w.Direct {
			n++
		}
		return n
	}
	return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a.Kind, b.Kind))
}

func (f *Fold) count(l line) {
	add := &publicv1.BackgroundWork{Kind: l.kind, Direct: l.direct, Total: 1}
	list := f.rec.Summary.Background
	i, ok := slices.BinarySearchFunc(list, add, byKind)
	if ok {
		list[i].Total++
		return
	}
	f.rec.Summary.Background = slices.Insert(list, i, add)
}

func (f *Fold) Streaming() []Change {
	var out []Change
	for _, t := range all[*turn](f.open, every) {
		for _, it := range t.inOrder() {
			if it.State == stateStreaming {
				out = append(out, Change{Kind: ChangeItem, ID: it.Id, TurnID: t.pb.Id, Live: true})
			}
		}
	}
	return out
}

func (f *Fold) Deleted() bool { return f.rec.GetDeleted() }

func (f *Fold) LastActivityAt() string { return f.rec.GetSummary().GetLastActivityAt() }

// Open lists the objects whose state can change without an event: the
// threads and tasks that are running or unknown, and the threads' open
// turns, a stable core contract (264 section 4.3).
func (f *Fold) Open() (out []Change) {
	for _, w := range all[work](f.open, every) {
		if _, r := w.row(); open(w.state()) {
			out = append(out, r.change(0))
		}
	}
	f.heads(all[*turn](f.open, every))
	f.changes = nil
	return out
}

func (f *Fold) QueueChanges() []Change {
	return each(f.waiting(stateQueued), func(in *kept) Change { return Change{Kind: ChangeItem, ID: in.pb.Id} })
}

// Since gives what changed after an event, or false when it is more than a
// limit. A fold that adopted an earlier one adds the new events to the turns
// it took over; other turns are read whole.
func (f *Fold) Since(after int64, limit int) ([]Change, bool) {
	var fresh, heads []*turn
	for k, o := range f.objects {
		if f.seq[k] > after {
			_, r := o.row()
			f.changes = append(f.changes, r.change(f.seq[k]))
		}
		if t, ok := o.(*turn); ok && t.items == nil && t.Closed > after {
			fresh = append(fresh, t)
		} else if ok && f.seq[k] > after {
			heads = append(heads, t)
		}
	}
	events := f.between(after, f.head, false, limit+1)
	if len(events)+len(f.changes) > limit {
		return nil, false
	}
	var more []*corev1.Event
	for _, e := range events {
		if t := f.turn(Place(e)); t == nil || t.items != nil {
			more = append(more, e)
		} else {
			fresh = append(fresh, t)
		}
	}
	f.fill(more)
	f.show(fresh)
	f.heads(heads)
	slices.SortStableFunc(f.changes, func(a, b Change) int {
		return cmp.Or(cmp.Compare(a.seq, b.seq), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID))
	})
	return f.flush(after), true
}

// Adopt takes over what an earlier fold of the session shows of the turns
// that were open then, with their live texts.
func (f *Fold) Adopt(old *Fold) {
	f.liveSeq = old.liveSeq
	for _, th := range all[*thread](old.open, every) {
		t, now := old.loaded(th.OpenTurn), f.loaded(th.OpenTurn)
		if t != nil && now != nil {
			now.items, now.pb.Results, now.pb.ModelMessageStops = t.items, t.pb.Results, t.pb.ModelMessageStops
		}
	}
	for k, o := range old.objects {
		if q, ok := o.(*kept); ok && f.objects[k] == nil {
			if t := f.loaded(q.pb.GetTurnId()); t != nil && t.items != nil {
				f.objects[k], f.seq[k] = q, old.seq[k]
			}
		}
	}
}
