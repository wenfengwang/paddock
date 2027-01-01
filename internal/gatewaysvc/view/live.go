// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"slices"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// Beside is what no event says of a session: the facts that its harness reported last, what it said of its threads and
// tasks when it had come to the event AsOf, and whether nobody hears its daemon.
type Beside struct {
	Live *publicv1.SessionLive
	Work *corev1.LiveWork
	AsOf int64
	Away bool
}

// Show has the fold show a session with what no event says of it.
func (f *Fold) Show(b Beside) {
	if b.AsOf < f.thread(mainThreadID).LiveFrom {
		b.Work = nil
	}
	f.beside = b
}

func (f *Fold) Live() *publicv1.SessionLive { return f.beside.Live }

// said is what the harness said of one of its threads or tasks, nil for nothing.
func said[T interface{ GetId() string }](list []T, id string) (one T) {
	if i := slices.IndexFunc(list, func(x T) bool { return x.GetId() == id }); i >= 0 {
		one = list[i]
	}
	return one
}

// unlike names the threads or the tasks of which a harness did not say the same twice.
func unlike[T interface {
	proto.Message
	GetId() string
}](now, was []T) (ids []string) {
	for _, x := range slices.Concat(now, was) {
		if id := x.GetId(); !slices.Contains(ids, id) && !proto.Equal(said(now, id), said(was, id)) {
			ids = append(ids, id)
		}
	}
	return ids
}

// away says that nobody can tell now what runs. While the sandbox sleeps that has its own reason.
func (f *Fold) away() bool { return f.beside.Away && !f.rec.Asleep }

// state is the state of a thread, a turn or a task as it is shown.
func (f *Fold) state(state string, reason *string) (string, *string) {
	if f.away() && open(state) {
		return stateUnknown, proto.String("daemon_unreachable")
	}
	return state, reason
}

func (f *Fold) showTurn(t *turn) *publicv1.Turn {
	pb := clone(t.pb)
	pb.State, pb.Reason = f.state(pb.State, pb.Reason)
	if pb.ModelMessageStops == nil {
		pb.ModelMessageStops = map[string]string{}
	}
	return pb
}

func (f *Fold) showThread(th *thread) *publicv1.Thread {
	pb := clone(th.pb)
	if live := said(f.beside.Work.GetThreads(), pb.Id); live != nil && th.LiveFrom <= f.beside.AsOf && pb.State != stateKilled {
		pb.Model, pb.Usage, pb.TotalTokens = live.Model, live.Usage, live.TotalTokens
		pb.Phases, pb.Phase, pb.Result, pb.Error = live.Phases, live.Phase, live.Result, live.Error
	}
	pb.State, pb.Reason = f.state(pb.State, pb.Reason)
	return pb
}

func (f *Fold) showTask(tk *task) *publicv1.Task {
	pb := clone(tk.pb)
	if live := said(f.beside.Work.GetTasks(), pb.Id); live != nil && open(pb.State) && seqOf(pb.Position) <= f.beside.AsOf {
		pb.Output = live.Output
	}
	pb.State, pb.Reason = f.state(pb.State, pb.Reason)
	return pb
}

// News are the threads, turns and tasks of which something that no event says is not what an earlier fold showed.
func (f *Fold) News(old *Fold) []Change {
	var out []Change
	if f.away() != old.away() {
		out = f.Open()
	}
	now, was := f.beside.Work, old.beside.Work
	for _, id := range unlike(now.GetThreads(), was.GetThreads()) {
		out = append(out, Change{Kind: ChangeThread, ID: id})
	}
	for _, id := range unlike(now.GetTasks(), was.GetTasks()) {
		out = append(out, Change{Kind: ChangeTask, ID: id})
	}
	for i := range out {
		out[i].Live = true
	}
	return out
}
