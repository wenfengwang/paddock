// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// childScene is a session whose main turn has a subagent that runs beside it.
func (e *env) childScene() string {
	e.t.Helper()
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_m")
	e.childEvent(s, "sub_1", nil, "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":true}`)
	e.childEvent(s, "sub_1", ptr("trn_s1"), "session.turn.started", `{"triggers":[]}`)
	return s
}

func (e *env) kill(session, typ, thread string, turn *string, data string) {
	e.t.Helper()
	e.append(&corev1.Event{SessionId: &session, ThreadId: &thread, TurnId: turn, Data: storetest.Data(typ, data)})
}

// gone writes what a daemon does that finds nothing of a session's background work any more.
func (e *env) gone(session string) {
	e.t.Helper()
	f, err := projection.LoadView(e.ctx, e.db.Pool, session, e.head(), e.clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	threads, _ := f.ThreadList(0, 1000)
	for _, th := range threads {
		if th.State == "running" && th.Kind != "main" {
			e.kill(session, "session.thread.killed", th.Id, th.OpenTurnId, `{"reason":"not_running"}`)
		}
	}
	tasks, _ := f.TaskList(0, 1000)
	for _, tk := range tasks {
		if tk.State == "running" {
			e.kill(session, "session.task.killed", tk.ThreadId, nil, `{"taskId":"`+tk.Id+`","reason":"not_running"}`)
		}
	}
}

func (e *env) reportLive(r *linkv1.LiveReport) bool {
	e.t.Helper()
	h, err := e.store.Log(e.agent).Head(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	changed, err := livefacts.Report(e.ctx, e.db.Pool, e.agent, h.Epoch, r)
	if err != nil {
		e.t.Fatal(err)
	}
	return changed
}

// hear has the daemon report a session's work as it is after the last event.
func (e *env) hear(session string, work *corev1.LiveWork) {
	e.t.Helper()
	e.reportLive(&linkv1.LiveReport{SessionId: session, Work: work, AsOf: &e.last(session).Id})
}

// heard has the gateway have heard the daemon at a time.
func (e *env) heard(at time.Time) {
	e.t.Helper()
	e.exec(`INSERT INTO gw_links (agent_id, gateway_instance, address, epoch, instance_id, last_heard) VALUES ($1, 'gw1', '', 1, 'inst-1', $2)
ON CONFLICT (agent_id) DO UPDATE SET last_heard = excluded.last_heard`, e.agent, at)
}

func TestAWatchShowsWhatTheDaemonReports(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.replay(s, "threads", 0, 0)
	report := func(text string) {
		e.hear(s, &corev1.LiveWork{Tasks: []*corev1.LiveTask{{Id: "bash_1", Output: &corev1.TaskOutput{Text: text, TotalBytes: int64(len(text))}}}})
	}
	report("one")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	nextTask := func() (sseFrame, map[string]any) {
		for {
			if f := next(t, ch); f.event == "task" {
				return f, f.data["task"].(map[string]any)
			}
		}
	}
	snap := next(t, ch)
	if tk := taskOf(t, snap.data["session"].(map[string]any), "bash_1"); tk["state"] != "running" || tk["output"].(map[string]any)["text"] != "one" {
		t.Fatalf("the snapshot shows %v", tk)
	}
	report("one two")
	if f, tk := nextTask(); tk["state"] != "running" || tk["output"].(map[string]any)["text"] != "one two" || f.data["cursor"] != nil {
		t.Fatalf("after the next report: %v", f.data)
	}
	e.hear(s, &corev1.LiveWork{})
	if f, tk := nextTask(); tk["state"] != "running" || tk["output"] != nil || f.data["cursor"] != nil {
		t.Fatalf("after a report without the task: %v", f.data)
	}
	e.gone(s)
	for {
		f, tk := nextTask()
		if tk["id"] == "bash_1" {
			if end, _ := tk["endedAt"].(map[string]any); tk["state"] != "killed" || tk["reason"] != "not_running" || end["recordedAt"] == nil || f.data["cursor"] == nil {
				t.Fatalf("after the daemon ended it: %v", f.data)
			}
			return
		}
	}
}

func TestAKillIsTheSameInAViewBuiltAnew(t *testing.T) {
	e := newEnv(t)
	s := e.childScene()
	e.gone(s)
	read := func() any {
		r := e.do("GET", "/v1/sessions/"+s+"/turns/trn_s1", "")
		e.want(r, 200, "")
		return r.body
	}
	want := read()
	if tr := want.(map[string]any); tr["state"] != "killed" || tr["reason"] != "not_running" || tr["endedAt"] == nil {
		t.Fatalf("the killed turn is %v", tr)
	}
	e.refold()
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("built anew it is %v, want %v", got, want)
	}
}

// stateOf is how a read or a frame shows each open thing of a session, and what it counts.
func stateOf(sum map[string]any, objects ...any) string {
	out := []string{}
	for _, v := range objects {
		for _, o := range v.([]any) {
			o := o.(map[string]any)
			out = append(out, strings.TrimSuffix(strings.Join([]string{o["id"].(string), o["state"].(string), reasonOf(o)}, " "), " "))
		}
	}
	slices.Sort(out)
	running, _ := json.Marshal(sum["running"])
	return strings.Join(out, ", ") + "; running " + string(running) + " " + backgroundJSON(sum)
}

func reasonOf(o map[string]any) string {
	r, _ := o["reason"].(string)
	return r
}

// TestADaemonThatNobodyHears: while nobody hears the daemon, nobody knows how it is with what is open, in a read, in a watch and in a
// list. What is over stays as it was.
func TestADaemonThatNobodyHears(t *testing.T) {
	e := newEnv(t)
	s := e.childScene()
	e.task(s, "trn_m", "bash_1", false)
	e.childEvent(s, "main", ptr("trn_m"), "session.task.started", `{"taskId":"mon_1","kind":"monitor"}`)
	e.childEvent(s, "main", ptr("trn_m"), "session.task.ended", `{"taskId":"mon_1","outcome":"completed"}`)
	idle := e.session(`{}`)
	e.startTurn(idle, "trn_i")
	e.endTurn(idle, "trn_i")
	reads := func(child, main string, running string) {
		t.Helper()
		want := "bash_1 " + child + ", mon_1 completed, sub_1 " + child + ", trn_m " + main + `; running true [{"direct":true,"kind":"subagent","running":` + running +
			`,"total":1},{"direct":true,"kind":"shell","running":` + running + `,"total":1},{"direct":true,"kind":"monitor","running":0,"total":1}]`
		view := e.do("GET", "/v1/sessions/"+s+"/view", "")
		e.want(view, 200, "")
		if got, want := stateOf(summaryIn(view.body), view.body["threads"], view.body["tasks"], view.body["turns"]), strings.Replace(want, ", mon_1", ", main "+main+", mon_1", 1); got != want {
			t.Errorf("the view shows\n%s, want\n%s", got, want)
		}
		threads, tasks, turns := e.do("GET", "/v1/sessions/"+s+"/threads", ""), e.do("GET", "/v1/sessions/"+s+"/tasks", ""), e.do("GET", "/v1/sessions/"+s+"/history", "")
		if got := stateOf(e.listed()[s], threads.body["data"], tasks.body["data"], turns.body["turns"]); got != want {
			t.Errorf("the lists show\n%s, want\n%s", got, want)
		}
		if tr := e.do("GET", "/v1/sessions/"+s+"/turns/trn_s1", "").body; tr["state"] != strings.Fields(child)[0] {
			t.Errorf("the subagent's turn is %v, want %s", tr, child)
		}
		if sum := e.listed()[idle]; sum["running"] != false || sum["lastTurn"].(map[string]any)["state"] != "completed" {
			t.Errorf("the idle session is %v", sum)
		}
	}
	e.heard(e.clock.Now())
	reads("running", "running", "1")

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	one, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	list, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	untilEvent(t, one, "synced")
	untilEvent(t, list, "synced")
	watched := func(state, reason string, running any) {
		t.Helper()
		seen := map[string]bool{}
		for want := []string{"main", "sub_1", "trn_m", "trn_s1", "bash_1", "session"}; slices.ContainsFunc(want, func(id string) bool { return !seen[id] }); {
			f := next(t, one)
			if f.data["cursor"] != nil {
				t.Errorf("a frame that no event stands for has a cursor: %v", f.data)
			}
			switch f.event {
			case "thread", "turn", "task":
				o := f.data[f.event].(map[string]any)
				if o["state"] != state || reasonOf(o) != reason {
					t.Errorf("%s is told as %v %v, want %s %s", o["id"], o["state"], o["reason"], state, reason)
				}
				seen[o["id"].(string)] = true
			case "session":
				if bg := summaryIn(f.data)["background"].([]any); bg[0].(map[string]any)["running"] != running || bg[2].(map[string]any)["running"] != 0.0 {
					t.Errorf("the session is told with %v", bg)
				}
				seen["session"] = true
			}
		}
		f := next(t, list)
		if ses, _ := f.data["session"].(map[string]any); f.event != "session" || ses["id"] != s || summaryIn(ses)["background"].([]any)[1].(map[string]any)["running"] != running {
			t.Errorf("the watched list tells %s %v", f.event, f.data)
		}
	}
	e.heard(e.clock.Now().Add(-46 * time.Second))
	watched("unknown", "daemon_unreachable", nil)
	reads("unknown daemon_unreachable", "unknown daemon_unreachable", "null")
	e.heard(e.clock.Now())
	watched("running", "", 1.0)
	reads("running", "running", "1")

	e.childEvent(idle, "main", nil, "session.task.started", `{"taskId":"bash_2","kind":"shell"}`)
	if got := sessionFrame(t, list, ""); got[idle] == nil || !tasksRun(got[idle]) {
		t.Errorf("after the daemon was back the list tells %v of work that begins", got)
	}
	e.heard(e.clock.Now().Add(-46 * time.Second))
	e.agentEvent("agent.sandbox.slept", `{}`)
	reads("unknown sandbox_asleep", "running", "0")
}
