// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func longSession(turns int) *logb {
	b := newLog()
	b.start()
	b.mainTurn("trn_0", "msg_u0")
	b.call("trn_0", "msg_c0")
	b.child("sub_open", "msg_c0", "trn_open", true)
	b.task("trn_0", "task_open")
	b.ev("session.turn.ended", "main", "trn_0", `{"outcome":"completed"}`)
	for i := 1; i <= turns; i++ {
		turn, call := fmt.Sprintf("trn_%d", i), fmt.Sprintf("msg_c%d", i)
		b.mainTurn(turn, fmt.Sprintf("msg_u%d", i))
		b.call(turn, call)
		b.child(fmt.Sprintf("sub_%d", i), call, fmt.Sprintf("trn_s%d", i), false)
		b.ev("session.turn.ended", fmt.Sprintf("sub_%d", i), fmt.Sprintf("trn_s%d", i), `{"outcome":"completed"}`)
		b.task(turn, fmt.Sprintf("task_%d", i))
		b.ev("session.task.ended", "main", turn, fmt.Sprintf(`{"taskId":"task_%d","outcome":"completed","exitCode":0}`, i))
		b.ev("session.turn.ended", "main", turn, `{"outcome":"completed"}`)
	}
	return b
}

func idsOf[T interface{ GetId() string }](list []T) string {
	out := make([]string, len(list))
	for i, x := range list {
		out[i] = x.GetId()
	}
	return strings.Join(out, ",")
}

func TestSnapshotHoldsItsPageAndTheOpenChildren(t *testing.T) {
	f := longSession(30).fold()
	snap, earlier := f.Snapshot(2)
	if got := idsOf(snap.Turns); got != "trn_29,trn_30" || encodePosition(earlier) != snap.Turns[0].Position.Value {
		t.Fatalf("turns %s, earlier %d", got, earlier)
	}
	if got := idsOf(snap.Threads); got != "main,sub_open,sub_29,sub_30" {
		t.Errorf("threads %s", got)
	}
	if got := idsOf(snap.Tasks); got != "task_open,task_29,task_30" {
		t.Errorf("tasks %s", got)
	}
	children := snap.Summary.Background
	if len(children) != 2 || children[0].Kind != "subagent" || !children[0].Direct || children[0].Total != 31 {
		t.Errorf("children %v", children)
	}
	if len(children) != 2 || children[1].Kind != "shell" || children[1].Total != 31 {
		t.Errorf("tasks %v", children)
	}
}

func TestEveryChildIsOnExactlyOneMainPage(t *testing.T) {
	f := longSession(30).fold()
	for _, limit := range []int{1, 3, 7, 50} {
		var threads, tasks []string
		for upTo := int64(0); ; {
			p, _ := f.History("main", upTo, limit)
			threads = append(threads, strings.Split(idsOf(p.Threads), ",")...)
			tasks = append(tasks, strings.Split(idsOf(p.Tasks), ",")...)
			if p.Earlier == 0 {
				break
			}
			upTo = p.Earlier
		}
		threads = slices.DeleteFunc(threads, func(s string) bool { return s == "" })
		tasks = slices.DeleteFunc(tasks, func(s string) bool { return s == "" })
		slices.Sort(threads)
		slices.Sort(tasks)
		if len(threads) != 31 || len(slices.Compact(slices.Clone(threads))) != 31 || slices.Contains(threads, "main") {
			t.Errorf("limit %d: threads %v", limit, threads)
		}
		if len(tasks) != 31 || len(slices.Compact(slices.Clone(tasks))) != 31 {
			t.Errorf("limit %d: tasks %v", limit, tasks)
		}
	}
	if p, _ := f.History("sub_3", 0, 50); len(p.Threads) != 0 || len(p.Tasks) != 0 {
		t.Errorf("a child thread's page holds threads %v and tasks %v", p.Threads, p.Tasks)
	}
}

func TestIdleThreadsAreNotOpen(t *testing.T) {
	f := longSession(5).fold()
	var open []string
	for _, c := range f.Open() {
		open = append(open, fmt.Sprintf("%s:%s", kindName(c.Kind), c.ID))
	}
	if got := strings.Join(open, ","); got != "thread:sub_open,turn:trn_open,task:task_open" {
		t.Errorf("open %s", got)
	}
	if hot := all[*thread](f.open, every); len(hot) != 2 {
		t.Errorf("the fold keeps %d threads hot, want main and sub_open", len(hot))
	}
}

func kindName(k ChangeKind) string {
	switch k {
	case ChangeThread:
		return "thread"
	case ChangeTurn:
		return "turn"
	case ChangeTask:
		return "task"
	}
	return "other"
}

func TestAPageStopsAtItsBudget(t *testing.T) {
	b := newLog()
	b.start()
	text := strings.Repeat("x", PageBudget/4)
	for i := 1; i <= 6; i++ {
		turn := fmt.Sprintf("trn_%d", i)
		b.mainTurn(turn, fmt.Sprintf("msg_u%d", i))
		b.ev("message.created", "main", turn, fmt.Sprintf(`{"state":"complete","message":{"id":"msg_a%d","kind":"assistant.text","text":%q,"replyTo":null,"metadata":{}}}`, i, text))
		b.ev("session.turn.ended", "main", turn, `{"outcome":"completed"}`)
	}
	big := strings.Repeat("y", 2*PageBudget)
	b.mainTurn("trn_7", "msg_u7")
	b.ev("message.created", "main", "trn_7", fmt.Sprintf(`{"state":"complete","message":{"id":"msg_a7","kind":"assistant.text","text":%q,"replyTo":null,"metadata":{}}}`, big))
	b.ev("session.turn.ended", "main", "trn_7", `{"outcome":"completed"}`)
	f := b.fold()
	snap, earlier := f.Snapshot(20)
	if got := idsOf(snap.Turns); got != "trn_7" || encodePosition(earlier) != snap.Turns[0].Position.Value {
		t.Fatalf("a turn over the budget: turns %s, earlier %d", got, earlier)
	}
	p, _ := f.History("main", earlier, 20)
	if got := idsOf(p.Turns); got != "trn_4,trn_5,trn_6" || encodePosition(p.Earlier) != p.Turns[0].Position.Value {
		t.Fatalf("the page before: turns %s, earlier %d", got, p.Earlier)
	}
}

func TestChildListsPageNewestFirst(t *testing.T) {
	f := longSession(4).fold()
	var got []string
	for at := int64(0); ; {
		list, next := f.ThreadList(at, 2)
		got = append(got, idsOf(list))
		if at = next; at == 0 {
			break
		}
	}
	if s := strings.Join(got, "|"); s != "sub_4,sub_3|sub_2,sub_1|sub_open" {
		t.Errorf("threads %s", s)
	}
	got = nil
	for at := int64(0); ; {
		list, next := f.TaskList(at, 3)
		got = append(got, idsOf(list))
		if at = next; at == 0 {
			break
		}
	}
	if s := strings.Join(got, "|"); s != "task_4,task_3,task_2|task_1,task_open" {
		t.Errorf("tasks %s", s)
	}
}
