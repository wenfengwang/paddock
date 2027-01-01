// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func bgOf(f *Fold) string {
	var threads, tasks []string
	for _, w := range f.Summary().Background {
		side, kind := &tasks, w.Kind
		if strings.HasPrefix(w.Kind, "subagent") || strings.HasPrefix(w.Kind, "workflow") {
			side, kind = &threads, w.Kind+"/nested"
			if w.Direct {
				kind = w.Kind + "/direct"
			}
		}
		if w.Running == nil {
			*side = []string{"null"}
		} else if *w.Running > 0 {
			*side = append(*side, fmt.Sprintf("%s:%d", kind, *w.Running))
		}
	}
	return strings.Join(threads, ",") + "|" + strings.Join(tasks, ",")
}

func wantBg(t *testing.T, f *Fold, want string) {
	t.Helper()
	if got := bgOf(f); got != want {
		t.Errorf("background %s, want %s", got, want)
	}
}

func (b *logb) thread(id, kind, parent string) {
	b.ev("session.thread.started", id, "", fmt.Sprintf(`{"kind":%q,"parentThreadId":%q}`, kind, parent))
}

func (b *logb) kindTask(id, kind string) {
	b.ev("session.task.started", "main", "trn_m", fmt.Sprintf(`{"taskId":%q,"kind":%q,"command":"x"}`, id, kind))
}

func TestBackgroundGroupsRunningWorkByKindAndParent(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_m", "msg_u1")
	b.call("trn_m", "msg_c")
	b.kindTask("oth_1", "other")
	b.kindTask("mon_1", "monitor")
	b.kindTask("oth_2", "other")
	b.task("trn_m", "bash_1")
	b.kindTask("bash_2", "shell")
	b.thread("wa_1", "workflow_agent", "wf_1")
	b.thread("wf_1", "workflow", "main")
	b.thread("wa_2", "workflow_agent", "wf_1")
	b.child("sub_1", "msg_c", "trn_s", false)
	b.thread("sub_2", "subagent", "sub_1")
	b.thread("sub_3", "subagent", "main")
	b.ev("session.thread.ended", "sub_3", "", `{"outcome":"completed"}`)
	b.child("sub_4", "msg_c", "trn_4", true)
	b.ev("session.turn.ended", "sub_4", "trn_4", `{"outcome":"completed"}`)
	b.ev("session.task.ended", "main", "trn_m", `{"taskId":"bash_2","outcome":"completed","exitCode":0}`)
	f := b.fold()
	if th, _ := f.Thread("sub_4"); th.State != "idle" {
		t.Fatalf("sub_4: %v", th)
	}
	wantBg(t, f, "subagent/direct:1,subagent/nested:1,workflow/direct:1,workflow_agent/nested:2|shell:1,monitor:1,other:2")

	f.Apply(b.ev("session.task.ended", "main", "trn_m", `{"taskId":"mon_1","outcome":"completed","exitCode":0}`))
	f.Apply(b.ev("session.thread.ended", "sub_2", "", `{"outcome":"completed"}`))
	wantBg(t, f, "subagent/direct:1,workflow/direct:1,workflow_agent/nested:2|shell:1,other:2")
}

func TestBackgroundIdleSessionHasEmptyGroups(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_m", "msg_u1")
	f := b.fold()
	if bg := f.Summary().Background; len(bg) != 0 {
		t.Errorf("background: %v", bg)
	}
}

func TestBackgroundKilledDirectSubagentLeavesItsGroup(t *testing.T) {
	b := scene()
	f := b.fold()
	wantBg(t, f, "subagent/direct:1|shell:1")
	b.threadKilled("sub_1", "trn_s")
	f.Apply(b.events[len(b.events)-1])
	wantBg(t, f, "|shell:1")
}

func TestBackgroundReusedThreadIDMovesItsCount(t *testing.T) {
	b := scene()
	b.ev("session.turn.ended", "sub_1", "trn_s", `{"outcome":"completed"}`)
	b.ev("session.thread.ended", "sub_1", "", `{"outcome":"completed"}`)
	b.thread("sub_1", "workflow", "sub_9")
	f := b.fold()
	wantBg(t, f, "workflow/nested:1|shell:1")
	f.Apply(b.ev("session.thread.started", "sub_1", "", `{"kind":"subagent","parentThreadId":"main"}`))
	wantBg(t, f, "subagent/direct:1|shell:1")
}

func TestBackgroundIsUnknownOnlyWhereSomethingIsOpen(t *testing.T) {
	b := scene()
	b.child("sub_2", "msg_c", "trn_2", true)
	b.thread("wf_1", "workflow", "main")
	b.ev("session.thread.ended", "wf_1", "", `{"outcome":"completed"}`)
	b.kindTask("mon_1", "monitor")
	b.ev("session.task.ended", "main", "trn_m", `{"taskId":"mon_1","outcome":"completed","exitCode":0}`)
	f := b.fold()
	f.Show(Beside{Away: true})
	var got []string
	for _, w := range f.Summary().Background {
		running := "null"
		if w.Running != nil {
			running = fmt.Sprint(*w.Running)
		}
		got = append(got, fmt.Sprintf("%s %s of %d", w.Kind, running, w.Total))
	}
	if want := []string{"subagent null of 2", "workflow 0 of 1", "shell null of 1", "monitor 0 of 1"}; !slices.Equal(got, want) {
		t.Errorf("background while the daemon is away: %q, want %q", got, want)
	}
	f.Show(Beside{})
	wantBg(t, f, "subagent/direct:2|shell:1")
	f.Show(Beside{Away: true})
	f.Apply(b.agent("agent.sandbox.slept", `{}`))
	wantBg(t, f, "|")
}

func TestBackgroundUnchangedByAnItemOnARunningThread(t *testing.T) {
	b := scene()
	f := b.fold()
	before := f.Summary()
	f.Apply(b.ev("message.created", "sub_1", "trn_s", `{"state":"complete","message":{"id":"msg_s1","kind":"assistant.text","text":"hi","replyTo":null,"metadata":{}}}`))
	if after := f.Summary(); !slices.EqualFunc(before.Background, after.Background, func(a, b *publicv1.BackgroundWork) bool { return proto.Equal(a, b) }) {
		t.Errorf("background moved: %v -> %v", before.Background, after.Background)
	}
}
