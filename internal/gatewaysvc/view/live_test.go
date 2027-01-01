// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
)

// reload stores the fold and opens it again.
func reload(t *testing.T, f *Fold) *Fold {
	t.Helper()
	for k := range f.objects {
		f.dirty[k] = true
	}
	rows, err := f.Take()
	if err != nil {
		t.Fatal(err)
	}
	g, err := Load(f.sessionID, rows, nil)
	if err != nil {
		t.Fatal(err)
	}
	g.whole = true
	return g
}

func threadOf(id, model string) *corev1.LiveThread { return &corev1.LiveThread{Id: id, Model: &model} }

func taskOf(id, output string) *corev1.LiveTask {
	return &corev1.LiveTask{Id: id, Output: &corev1.TaskOutput{Text: output}}
}

// hear shows a report of the harness that was at the last event.
func (f *Fold) hear(threads []*corev1.LiveThread, tasks ...*corev1.LiveTask) {
	f.Show(Beside{Work: &corev1.LiveWork{Threads: threads, Tasks: tasks}, AsOf: f.head})
}

func modelOf(f *Fold, id string) string {
	th, _ := f.Thread(id)
	return th.GetModel()
}

func outputOf(f *Fold, id string) string {
	tk, _ := f.Task(id)
	return tk.GetOutput().GetText()
}

func TestAReportShowsWhatNoEventSays(t *testing.T) {
	b := scene()
	f := b.fold()
	facts := &corev1.LiveThread{Id: "sub_1", Model: proto.String("opus"), Usage: &corev1.Usage{InputTokens: 3}, TotalTokens: proto.Int64(7),
		Phases: &corev1.WorkflowPhaseList{Values: []*corev1.WorkflowPhase{{}}}, Phase: proto.Int64(1), Result: proto.String("done"), Error: proto.String("late")}
	f.hear([]*corev1.LiveThread{threadOf("main", "sonnet"), facts, threadOf("sub_unknown", "x")}, taskOf("bash_1", "half"), taskOf("bash_unknown", "x"))
	th, _ := f.Thread("sub_1")
	got := &corev1.LiveThread{Id: th.Id, Model: th.Model, Usage: th.Usage, TotalTokens: th.TotalTokens, Phases: th.Phases, Phase: th.Phase, Result: th.Result, Error: th.Error}
	if !proto.Equal(got, facts) {
		t.Errorf("the subagent shows %v, want %v", got, facts)
	}
	snap, _ := f.Snapshot(20)
	if modelOf(f, "main") != "sonnet" || snap.Threads[0].GetModel() != "sonnet" || snap.Threads[1].GetModel() != "opus" || snap.Tasks[0].GetOutput().GetText() != "half" {
		t.Errorf("the snapshot shows %v and %v", snap.Threads, snap.Tasks)
	}
	if page, _ := f.ThreadList(0, 10); page[0].GetModel() != "opus" {
		t.Errorf("the list of threads shows %v", page)
	}
	if page, _ := f.TaskList(0, 10); page[0].GetOutput().GetText() != "half" {
		t.Errorf("the list of tasks shows %v", page)
	}
	if again := reload(t, f); modelOf(again, "sub_1") != "" || outputOf(again, "bash_1") != "" {
		t.Error("what no event says was stored")
	}
}

func TestAReportDecidesNoState(t *testing.T) {
	f := scene().fold()
	f.hear(nil)
	wantTurn(t, f, "trn_s", "running", "")
	wantTask(t, f, "bash_1", "running", "")
	f.hear([]*corev1.LiveThread{{Id: "main"}, {Id: "sub_1", Running: false}})
	wantTurn(t, f, "trn_s", "running", "")
	wantBg(t, f, "subagent/direct:1|shell:1")
}

func TestAReportIsOfWhatBeganBeforeIt(t *testing.T) {
	b := scene()
	f := b.fold()
	report := Beside{Work: &corev1.LiveWork{Threads: []*corev1.LiveThread{threadOf("main", "sonnet"), threadOf("sub_1", "old")},
		Tasks: []*corev1.LiveTask{taskOf("bash_1", "old")}}, AsOf: f.Head()}
	want := func(what, model, output string) {
		t.Helper()
		f = b.fold()
		f.Show(report)
		if got := modelOf(f, "sub_1"); got != model {
			t.Errorf("%s: the subagent has the model %q, want %q", what, got, model)
		}
		if got := outputOf(f, "bash_1"); got != output {
			t.Errorf("%s: the task has the output %q, want %q", what, got, output)
		}
	}
	want("at the report", "old", "old")
	b.ev("session.turn.ended", "sub_1", "trn_s", `{"outcome":"completed"}`)
	want("after the subagent's turn", "old", "old")
	b.ev("session.turn.started", "sub_1", "trn_next", `{"triggers":[]}`)
	want("in its next turn", "old", "old")
	b.ev("session.thread.ended", "sub_1", "", `{"outcome":"completed"}`)
	want("after its end", "old", "old")
	b.ev("session.task.ended", "main", "trn_m", `{"taskId":"bash_1","outcome":"completed","output":{"text":"all","totalBytes":3,"truncated":false}}`)
	want("after the task's end", "old", "all")
	b.task("trn_m", "bash_1")
	b.thread("sub_1", "subagent", "main")
	want("after both began again", "", "")
	b.threadKilled("sub_1", "")
	report.AsOf = f.Head()
	want("of a killed thread", "", "old")
	b.ev("session.thread.started", "main", "", `{"kind":"main","harnessSessionId":"another"}`)
	want("after the harness's next start", "", "")
	if model := modelOf(f, "main"); model != "" {
		t.Errorf("the main thread has the model %q of the harness before", model)
	}
}

func TestNewsAreWhatIsShownOtherwise(t *testing.T) {
	b := scene()
	news := func(old, now Beside) string {
		was, is := b.fold(), b.fold()
		old.AsOf, now.AsOf = was.Head(), is.Head()
		was.Show(old)
		is.Show(now)
		var out []string
		for _, c := range is.News(was) {
			if !c.Live {
				t.Errorf("%v came with no event and is not live", c)
			}
			out = append(out, string(c.Kind)+" "+c.ID)
		}
		return strings.Join(out, ", ")
	}
	work := func(sub, bash string) *corev1.LiveWork {
		return &corev1.LiveWork{Threads: []*corev1.LiveThread{threadOf("main", "sonnet"), threadOf("sub_1", sub)}, Tasks: []*corev1.LiveTask{taskOf("bash_1", bash)}}
	}
	const open = "thread main, turn trn_m, thread sub_1, turn trn_s, task bash_1"
	for _, c := range []struct {
		what     string
		old, now Beside
		want     string
	}{
		{"nothing", Beside{Work: work("a", "x")}, Beside{Work: work("a", "x")}, ""},
		{"the first report", Beside{}, Beside{Work: work("a", "x")}, "thread main, thread sub_1, task bash_1"},
		{"a model", Beside{Work: work("a", "x")}, Beside{Work: work("b", "x")}, "thread sub_1"},
		{"an output", Beside{Work: work("a", "x")}, Beside{Work: work("a", "y")}, "task bash_1"},
		{"what a report leaves out", Beside{Work: work("a", "x")}, Beside{Work: &corev1.LiveWork{Threads: []*corev1.LiveThread{threadOf("main", "sonnet")}}}, "thread sub_1, task bash_1"},
		{"a daemon that is away", Beside{}, Beside{Away: true}, open},
		{"and heard again", Beside{Away: true}, Beside{}, open},
		{"and still away", Beside{Away: true}, Beside{Away: true}, ""},
	} {
		if got := news(c.old, c.now); got != c.want {
			t.Errorf("%s changed %q, want %q", c.what, got, c.want)
		}
	}
}

func TestWhileTheDaemonIsAwayNobodyKnows(t *testing.T) {
	b := scene()
	b.thread("sub_new", "subagent", "main")
	f := b.fold()
	f.Show(Beside{Away: true})
	for _, id := range []string{"trn_m", "trn_s"} {
		wantTurn(t, f, id, "unknown", "daemon_unreachable")
		if head, _ := f.TurnHead(id); head.State != "unknown" || head.GetReason() != "daemon_unreachable" {
			t.Errorf("the head of %s: %s/%s", id, head.State, head.GetReason())
		}
	}
	wantTask(t, f, "bash_1", "unknown", "daemon_unreachable")
	for id, want := range map[string]string{"main": "unknown", "sub_1": "unknown", "sub_new": "unknown"} {
		if th, _ := f.Thread(id); th.State != want {
			t.Errorf("the thread %s is %s, want %s", id, th.State, want)
		}
	}
	if s := f.Summary(); !s.Running || s.LastTurn.State != "unknown" || s.LastTurn.GetReason() != "daemon_unreachable" {
		t.Errorf("the summary: %v", s)
	}
	f = reload(t, f)
	wantTurn(t, f, "trn_s", "running", "")

	for _, way := range [][]string{
		{"agent.sandbox.slept", "agent.sandbox.rolled_back"},
		{"agent.sandbox.lost", "agent.sandbox.recreated"},
		{"agent.sandbox.slept", "agent.sandbox.woke"},
	} {
		b := newLog()
		b.start()
		b.mainTurn("trn_m", "msg_u1")
		data := map[string]string{"agent.sandbox.woke": `{"trigger":"message"}`, "agent.sandbox.lost": `{"message":"gone"}`,
			"agent.sandbox.rolled_back": `{"snapshotAt":"2026-12-08T09:00:00.000Z"}`}
		b.agent(way[0], cmpOr(data[way[0]], `{}`))
		f := b.fold()
		f.Show(Beside{Away: true})
		wantTurn(t, f, "trn_m", "running", "")
		b.agent(way[1], cmpOr(data[way[1]], `{}`))
		b.call("trn_m", "msg_c")
		b.child("sub_1", "msg_c", "trn_s", false)
		f = b.fold()
		f.Show(Beside{Away: true})
		wantTurn(t, f, "trn_s", "unknown", "daemon_unreachable")
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

const asks = `{"questions":[{"id":"q1","prompt":"ok?","options":[],"multiSelect":false,"freeText":true}]}`

// A daemon that is gone left a foreground subagent, one in the background, one without a turn, and a task.
func TestLeftEndsWhatNothingElseEnds(t *testing.T) {
	left := func(b *logb) []string {
		var out []string
		for _, e := range b.fold().Left() {
			if e.GetSessionId() != "ses_1" {
				t.Errorf("an end of the session %q", e.GetSessionId())
			}
			d := e.GetData()
			reason := d.GetSessionThreadKilled().GetReason() + d.GetSessionTaskKilled().GetReason()
			out = append(out, strings.TrimSpace(fmt.Sprintf("%s %s %s %s", e.GetThreadId(), e.GetTurnId(), d.GetSessionTaskKilled().GetTaskId(), reason)))
		}
		slices.Sort(out)
		return out
	}
	begin := func() *logb {
		b := scene()
		b.call("trn_m", "msg_bg")
		b.child("sub_bg", "msg_bg", "trn_bg", true)
		b.ev("session.question.asked", "sub_bg", "trn_bg", asks)
		b.thread("sub_new", "subagent", "main")
		return b
	}
	stop := func(b *logb) *logb {
		b.ev("message.queued", "main", "", `{"message":{"id":"msg_stop","kind":"user.stop","replyTo":null,"metadata":{}}}`)
		return b
	}
	beside := []string{"main  bash_1 not_running", "sub_bg trn_bg  not_running", "sub_new   not_running"}
	idle := begin()
	idle.ev("session.turn.ended", "main", "trn_m", `{"outcome":"completed","summary":null}`)
	for _, c := range []struct {
		what string
		log  *logb
		want []string
	}{
		{"an open main turn", begin(), nil},
		{"one with a stop", stop(begin()), beside},
		{"an idle main thread", idle, append(slices.Clone(beside), "sub_1 trn_s  not_running")},
	} {
		slices.Sort(c.want)
		if got := left(c.log); !slices.Equal(got, c.want) {
			t.Errorf("%s: ended %q, want %q", c.what, got, c.want)
		}
	}
	for _, e := range idle.fold().Left() {
		typ, turn := "session.task.killed", e.GetTurnId()
		if e.GetData().GetSessionThreadKilled() != nil {
			typ = "session.thread.killed"
		}
		idle.build(idle.next(), typ, e.GetThreadId(), turn, "ses_1", "", `{"reason":"not_running"`+map[bool]string{true: `,"taskId":"bash_1"`}[typ == "session.task.killed"]+`}`)
	}
	f := idle.fold()
	if len(f.Left()) != 0 || f.Asks() || f.Busy() {
		t.Errorf("after the ends there is still something: %v, a question %t", f.Left(), f.Asks())
	}
	wantBg(t, f, "|")
}

func TestBusyIsWhatWaitsForNoAnswer(t *testing.T) {
	b := newLog()
	busy := func(what string, want bool) {
		t.Helper()
		if got := b.fold().Busy(); got != want {
			t.Errorf("%s: busy %t, want %t", what, got, want)
		}
	}
	b.start()
	busy("an idle session", false)
	b.mainTurn("trn_m", "msg_u1")
	busy("a turn", true)
	b.ev("session.question.asked", "main", "trn_m", asks)
	busy("a turn that asks", false)
	b.call("trn_m", "msg_c")
	b.child("sub_1", "msg_c", "trn_s", true)
	busy("a turn that asks beside a subagent", true)
	b.ev("session.question.asked", "sub_1", "trn_s", asks)
	busy("both ask", false)
	b.task("trn_m", "bash_1")
	busy("both ask beside a task", true)
	b.ev("session.task.ended", "main", "trn_m", `{"taskId":"bash_1","outcome":"completed","exitCode":0}`)
	b.thread("sub_new", "subagent", "main")
	busy("both ask beside a subagent without a turn", true)
}
