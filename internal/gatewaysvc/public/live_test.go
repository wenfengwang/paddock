// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func (e *env) report(session, model string, at time.Time) bool {
	e.t.Helper()
	return e.reportLive(&linkv1.LiveReport{SessionId: session, CheckedAt: corejson.FormatTime(at), Facts: &corev1.LiveFacts{Model: proto.String(model),
		Commands: &corev1.CommandList{Values: []*corev1.Command{{Name: "review", Scope: proto.String("project")}}}}})
}

func liveModel(v any) string {
	live, _ := v.(map[string]any)
	facts, _ := live["facts"].(map[string]any)
	m, _ := facts["model"].(string)
	return m
}

func (e *env) viewLive(s string) map[string]any {
	e.t.Helper()
	r := e.do("GET", "/v1/sessions/"+s+"/view", "")
	e.want(r, 200, "")
	live, _ := r.body["live"].(map[string]any)
	return live
}

func TestLiveIsTheStoredReport(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	if live := e.viewLive(s); live != nil {
		t.Fatalf("never reported: %v", live)
	}
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	if !e.report(s, "claude-opus-5-5", at) {
		t.Fatal("a first report is a change")
	}
	if live := e.viewLive(s); liveModel(live) != "claude-opus-5-5" || live["checkedAt"] != "2026-12-09T10:00:00.000Z" {
		t.Fatalf("asleep: live %v", live)
	}
	if e.life.woken() != 0 {
		t.Fatalf("a live read woke %d", e.life.woken())
	}
	if e.report(s, "claude-opus-5-5", at.Add(time.Minute)) {
		t.Fatal("the same facts again are no change")
	}
	if live := e.viewLive(s); live["checkedAt"] != "2026-12-09T10:01:00.000Z" {
		t.Fatalf("checkedAt after a report of the same facts: %v", live)
	}
	if e.report(s, "claude-sonnet-5-5", at) {
		t.Fatal("an older report replaced a newer one")
	}
	if _, err := e.db.Pool.Exec(e.ctx, `UPDATE gw_agents SET epoch = epoch + 1 WHERE agent_id = $1`, e.agent); err != nil {
		t.Fatal(err)
	}
	if !e.report(s, "claude-sonnet-5-5", at.Add(-time.Hour)) {
		t.Fatal("a report of a later epoch with an earlier clock was dropped")
	}
	if e.report(s, "claude-opus-5-5", at.Add(-2*time.Hour)) {
		t.Fatal("an older report of the same epoch replaced a newer one")
	}
	if !e.report(s, "claude-opus-5-5", at) {
		t.Fatal("a newer report of the same epoch was dropped")
	}

	for _, path := range []string{"/v1/sessions/" + s, "/v1/agents/" + e.agent + "/sessions"} {
		if r := e.do("GET", path, ""); strings.Contains(string(r.raw), "claude-opus-5-5") || strings.Contains(string(r.raw), `"live"`) {
			t.Fatalf("%s carries live facts: %s", path, r.raw)
		}
	}
	if live := e.viewLive(s); liveModel(live) != "claude-opus-5-5" {
		t.Fatalf("the snapshot's live: %v", live)
	}
}

func TestLiveSurvivesAGatewayRestart(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.report(s, "claude-opus-5-5", time.Now())
	restarted := newEnvOn(t, e)
	if live := restarted.viewLive(s); liveModel(live) != "claude-opus-5-5" || live["checkedAt"] == nil {
		t.Fatalf("after a restart: %v", live)
	}
}

func TestLiveWatchFrames(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	snap := next(t, ch)
	if snap.event != "snapshot" || snap.data["session"].(map[string]any)["live"] != nil {
		t.Fatalf("first frame %s %v", snap.event, snap.data)
	}
	for f := next(t, ch); f.event != "synced"; f = next(t, ch) {
		if f.event == "live" {
			t.Fatalf("a live frame before any report: %v", f.data)
		}
	}

	told := e.db.Changes.Watch(ctx, livefacts.Topic(s))
	at := time.Now().UTC().Truncate(time.Millisecond)
	e.report(s, "claude-opus-5-5", at)
	f := next(t, ch)
	if f.event != "live" || liveModel(f.data["live"]) != "claude-opus-5-5" || f.data["cursor"] != nil || f.id != "" {
		t.Fatalf("after a report: %s %v", f.event, f.data)
	}
	select {
	case <-told:
	case <-time.After(time.Minute):
		t.Fatal("no watch is told of a report")
	}
	e.report(s, "claude-opus-5-5", at.Add(time.Second))
	e.report(s, "claude-sonnet-5-5", at.Add(2*time.Second))
	f = next(t, ch)
	if f.event != "live" || liveModel(f.data["live"]) != "claude-sonnet-5-5" {
		t.Fatalf("the same facts again pushed a frame, or the change did not: %s %v", f.event, f.data)
	}
	select {
	case f := <-ch:
		if f.event == "live" {
			t.Fatalf("one change pushed two live frames: %v", f.data)
		}
	case <-time.After(300 * time.Millisecond):
	}
	cancel()

	ctx2, cancel2 := context.WithCancel(e.ctx)
	defer cancel2()
	ch2, _ := e.stream(ctx2, "/v1/sessions/"+s+"/watch")
	snap = next(t, ch2)
	if liveModel(snap.data["session"].(map[string]any)["live"]) != "claude-sonnet-5-5" {
		t.Fatalf("a new snapshot's live: %v", snap.data["session"].(map[string]any)["live"])
	}
	cursor := snap.id
	cancel2()

	ctx3, cancel3 := context.WithCancel(e.ctx)
	defer cancel3()
	ch3, _ := e.stream(ctx3, "/v1/sessions/"+s+"/watch?since="+cursor)
	var resumed []string
	for f := next(t, ch3); ; f = next(t, ch3) {
		resumed = append(resumed, f.event)
		if f.event == "live" && liveModel(f.data["live"]) != "claude-sonnet-5-5" {
			t.Fatalf("a resumed watch's live: %v", f.data)
		}
		if f.event == "synced" {
			break
		}
	}
	if n := len(resumed); n < 2 || strings.Join(resumed[n-2:], ",") != "live,synced" {
		t.Fatalf("a resumed watch: %v", resumed)
	}
	for _, kind := range resumed[:len(resumed)-2] {
		if kind != "session" && kind != "thread" {
			t.Fatalf("a resumed watch with nothing new: %v", resumed)
		}
	}
}

func TestLiveIsInNoSessionListOrAgentWatch(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	s := e.sessionOf(e.agent)
	e.report(s, "live-model-1", time.Now())
	if r := e.do("GET", "/v1/projects/"+testProject+"/sessions?agent="+e.agent, ""); strings.Contains(string(r.raw), "live-model-1") || strings.Contains(string(r.raw), `"live"`) {
		t.Fatalf("the project session list carries live facts: %s", r.raw)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	pch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	ach, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/watch")
	carries := func(f sseFrame) bool {
		b, _ := json.Marshal(f.data)
		return f.event == "live" || strings.Contains(string(b), "live-model") || strings.Contains(string(b), `"live"`)
	}
	for _, ch := range []<-chan sseFrame{pch, ach} {
		for f := next(t, ch); f.event != "synced"; f = next(t, ch) {
			if carries(f) {
				t.Fatalf("a watch's catch-up carries live facts: %s %v", f.event, f.data)
			}
		}
	}

	e.report(s, "live-model-2", time.Now())
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":1}}`), 200, "")
	for f := next(t, pch); ; f = next(t, pch) {
		if carries(f) {
			t.Fatalf("the agent session watch carries live facts: %s %v", f.event, f.data)
		}
		if f.event == "session" {
			break
		}
	}
	e.agentEvent("agent.sandbox.slept", `{}`)
	for f := next(t, ach); f.event != "marker"; f = next(t, ach) {
		if carries(f) {
			t.Fatalf("the agent watch carries live facts: %s %v", f.event, f.data)
		}
	}
}

func (e *env) reportHarness(harness string, commands []string, subagents []string, at time.Time) {
	e.t.Helper()
	f := &publicv1.AgentHarness{Commands: &corev1.CommandList{}}
	for _, c := range commands {
		f.Commands.Values = append(f.Commands.Values, &corev1.Command{Name: c})
	}
	if subagents != nil {
		f.Subagents = &corev1.SubagentList{}
		for _, n := range subagents {
			f.Subagents.Values = append(f.Subagents.Values, &corev1.Subagent{Name: n})
		}
	}
	var epoch int64
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT epoch FROM gw_agents WHERE agent_id = $1`, e.agent).Scan(&epoch); err != nil {
		e.t.Fatal(err)
	}
	if err := livefacts.ReportHarness(e.ctx, e.db.Pool, e.agent, epoch, harness, f, at); err != nil {
		e.t.Fatal(err)
	}
}

const unprobed = `{"harnesses":[{"harness":"claude-code","commands":null,"subagents":null,"checkedAt":null},` +
	`{"harness":"codex","commands":null,"subagents":null,"checkedAt":null},` +
	`{"harness":"pi","commands":null,"subagents":null,"checkedAt":null},` +
	`{"harness":"native","commands":null,"subagents":null,"checkedAt":null}]}`

func TestAgentHarnessesAreTheLastProbeOfEachHarness(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	path := "/v1/agents/" + e.agent + "/harnesses"
	r := e.do("GET", path, "")
	e.want(r, 200, "")
	if string(r.raw) != unprobed {
		t.Fatalf("never probed: %s", r.raw)
	}
	var activity any
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT activity_at FROM gw_agent_state WHERE agent_id = $1`, e.agent).Scan(&activity); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	e.reportHarness("claude-code", []string{"compact", "review"}, []string{"general-purpose", "Explore"}, at)
	e.reportHarness("codex", []string{}, nil, at)
	e.reportHarness("native", []string{}, []string{"general-purpose"}, at)
	r = e.do("GET", path, "")
	want := `{"harnesses":[{"harness":"claude-code","commands":[{"name":"compact","description":null,"argumentHint":null,"scope":null},` +
		`{"name":"review","description":null,"argumentHint":null,"scope":null}],` +
		`"subagents":[{"name":"general-purpose","description":null},{"name":"Explore","description":null}],"checkedAt":"2026-12-09T10:00:00.000Z"},` +
		`{"harness":"codex","commands":[],"subagents":null,"checkedAt":"2026-12-09T10:00:00.000Z"},` +
		`{"harness":"pi","commands":null,"subagents":null,"checkedAt":null},` +
		`{"harness":"native","commands":[],"subagents":[{"name":"general-purpose","description":null}],"checkedAt":"2026-12-09T10:00:00.000Z"}]}`
	if string(r.raw) != want {
		t.Fatalf("after three reports:\n got %s\nwant %s", r.raw, want)
	}
	var after any
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT activity_at FROM gw_agent_state WHERE agent_id = $1`, e.agent).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != activity {
		t.Fatalf("a harness report moved the agent's activity from %v to %v", activity, after)
	}

	e.reportHarness("claude-code", []string{"stale"}, nil, at.Add(-time.Minute))
	if r = e.do("GET", path, ""); strings.Contains(string(r.raw), "stale") || !strings.Contains(string(r.raw), `"Explore"`) {
		t.Fatalf("an older report replaced the row: %s", r.raw)
	}
	e.reportHarness("claude-code", []string{"newer"}, []string{"Plan"}, at.Add(time.Minute))
	if r = e.do("GET", path, ""); !strings.Contains(string(r.raw), `"newer"`) || strings.Contains(string(r.raw), "Explore") ||
		!strings.Contains(string(r.raw), `"2026-12-09T10:01:00.000Z"`) {
		t.Fatalf("a newer report did not replace the row: %s", r.raw)
	}

	s := e.session(`{}`)
	e.report(s, "m", at.Add(2*time.Minute))
	if r = e.do("GET", path, ""); strings.Contains(string(r.raw), `"review"`) || !strings.Contains(string(r.raw), `"newer"`) {
		t.Fatalf("a session's live facts changed the agent's harnesses: %s", r.raw)
	}
	if e.life.woken() != 0 {
		t.Fatalf("a harnesses read woke %d", e.life.woken())
	}
	e.want(e.do("GET", "/v1/agents/"+ids.New("agt")+"/harnesses", ""), 404, "not_found")
}

func TestAgentHarnessesPreferTheLaterEpoch(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	e.reportHarness("claude-code", []string{"old"}, nil, at)
	if _, err := e.db.Pool.Exec(e.ctx, `UPDATE gw_agents SET epoch = epoch + 1 WHERE agent_id = $1`, e.agent); err != nil {
		t.Fatal(err)
	}
	e.reportHarness("claude-code", []string{"new"}, nil, at.Add(-time.Hour))
	if r := e.do("GET", "/v1/agents/"+e.agent+"/harnesses", ""); !strings.Contains(string(r.raw), `"new"`) || strings.Contains(string(r.raw), `"old"`) {
		t.Fatalf("a report of an earlier epoch with a later clock won: %s", r.raw)
	}
	var epoch int64
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT epoch FROM gw_agents WHERE agent_id = $1`, e.agent).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if err := livefacts.ReportHarness(e.ctx, e.db.Pool, e.agent, epoch-1, "claude-code",
		&publicv1.AgentHarness{Commands: &corev1.CommandList{Values: []*corev1.Command{{Name: "fenced"}}}}, at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r := e.do("GET", "/v1/agents/"+e.agent+"/harnesses", ""); strings.Contains(string(r.raw), "fenced") {
		t.Fatalf("a report from an old epoch's daemon was stored: %s", r.raw)
	}
}

func TestAgentHarnessesArePurgedWithTheAgent(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	e.reportHarness("pi", []string{"review"}, nil, time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC))
	tx, err := e.db.Pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := livefacts.Purge(e.ctx, tx, e.agent); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT count(*) FROM gw_agent_harness WHERE agent_id = $1`, e.agent).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows after the purge (%v)", n, err)
	}
}
