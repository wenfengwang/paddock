// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"fmt"
	"net/url"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func (e *env) recordCall(agent, session, scope, provider, model, mode string, at time.Time, tokens usage.Tokens) {
	e.t.Helper()
	s := &usage.Store{DB: e.db, Now: e.clock.Now}
	if err := s.RecordModelCall(e.ctx, usage.ModelCall{ID: ids.New(usage.CallIDPrefix), At: at, Project: e.project, Agent: agent, Session: session,
		Provider: provider, Scope: scope, Model: model, Mode: mode, ReportKind: usage.ReportFinal, Usage: tokens, DurationMs: 1000, OK: true}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) usage(path string, q url.Values) []map[string]any {
	e.t.Helper()
	pattern := map[byte]string{'p': "/v1/projects/{projectId}/usage", 'a': "/v1/agents/{agentId}/usage", 's': "/v1/sessions/{sessionId}/usage"}[path[4]]
	r := e.do(call{method: "GET", pattern: pattern, path: path + "?" + q.Encode()})
	e.want(r, 200, "")
	return list(r.json(e.t)["rows"])
}

func num(v any) float64 { return v.(float64) }

func list(v any) []map[string]any {
	var out []map[string]any
	for _, x := range v.([]any) {
		out = append(out, x.(map[string]any))
	}
	return out
}

func TestUsageRoutes(t *testing.T) {
	e := newEnv(t)
	agent, other := e.createAgent(nil)["id"].(string), e.createAgent(nil)["id"].(string)
	s1, s2 := e.session(agent), e.session(agent)
	day := e.clock.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	early, late := day.Add(18*time.Hour+10*time.Minute), day.Add(19*time.Hour+10*time.Minute)
	e.recordCall(agent, s1, usage.ScopeDeployment, "builtin", "claude-opus-5-5", "", early, usage.Tokens{Input: 1000, Output: 2000, CacheRead: 3000, CacheWrite: 4000})
	e.recordCall(agent, s1, usage.ScopeDeployment, "builtin", "claude-opus-5-5", "fast", late, usage.Tokens{Input: 100})
	e.recordCall(agent, s2, usage.ScopeProject, "byok", "m1", "", late, usage.Tokens{Input: 7, Output: 8})
	e.recordCall(other, "", usage.ScopeDeployment, "builtin", "claude-haiku-5-5", "", late, usage.Tokens{Output: 1_000_000})
	if err := (&usage.Store{DB: e.db, Now: e.clock.Now}).RecordSandboxRun(e.ctx, usage.SandboxRun{Project: e.project, Agent: agent, Provider: "builtin", Scope: usage.ScopeDeployment,
		StartedAt: day.Add(10 * time.Hour), EndedAt: day.Add(10*time.Hour + 30*time.Minute), VCPUs: 2, MemoryGiB: 4}); err != nil {
		t.Fatal(err)
	}

	byModel := url.Values{"group": {"provider", "model", "mode"}}
	ses := e.usage("/v1/sessions/"+s1+"/usage", nil)
	if len(ses) != 1 || num(ses[0]["requests"]) != 2 || num(ses[0]["seconds"]) != 0 || ses[0]["start"] != nil || ses[0]["scope"] != nil || ses[0]["model"] != nil || ses[0]["costUsd"] != nil {
		t.Fatalf("session usage %v", ses)
	}
	if u := ses[0]["usage"].(map[string]any); num(u["inputTokens"]) != 1100 || num(u["cacheWriteTokens"]) != 4000 {
		t.Fatalf("session tokens %v", u)
	}
	models := e.usage("/v1/sessions/"+s1+"/usage", byModel)
	if len(models) != 2 || models[0]["mode"] != nil || models[1]["mode"] != "fast" || models[0]["provider"] != "builtin" || models[0]["scope"] != "deployment" || models[0]["costUsd"] != nil {
		t.Fatalf("session models %v", models)
	}

	if m := e.usage("/v1/sessions/"+s2+"/usage", byModel); len(m) != 1 || m[0]["provider"] != "byok" || m[0]["scope"] != "project" || m[0]["model"] != "m1" {
		t.Fatalf("byok session usage %v", m)
	}

	e.want(e.do(call{method: "DELETE", pattern: "/v1/sessions/{sessionId}", path: "/v1/sessions/" + s2}), 204, "")
	if deleted := e.usage("/v1/sessions/"+s2+"/usage", byModel); len(deleted) != 1 || num(deleted[0]["requests"]) != 1 {
		t.Fatalf("a deleted session's usage %v", deleted)
	}

	agt := e.usage("/v1/agents/"+agent+"/usage", byModel)
	if sb := agt[0]; len(agt) != 4 || num(sb["requests"]) != 0 || num(sb["seconds"]) != 1800 || num(sb["vcpuSeconds"]) != 3600 || num(sb["gibSeconds"]) != 7200 || sb["scope"] != "deployment" || sb["model"] != nil {
		t.Fatalf("agent usage %v", agt)
	}
	if total := e.usage("/v1/agents/"+agent+"/usage", nil); len(total) != 1 || num(total[0]["requests"]) != 3 || num(total[0]["durationMs"]) != 3000 || num(total[0]["seconds"]) != 1800 {
		t.Fatalf("agent usage in total %v", total)
	}
	q := url.Values{"from": {corejson.FormatTime(late.Add(-5 * time.Minute))}}
	if since := e.usage("/v1/agents/"+agent+"/usage", q); num(since[0]["requests"]) != 2 || num(since[0]["seconds"]) != 0 {
		t.Fatalf("agent usage since %s: %v", q.Get("from"), since)
	}
	for _, w := range []struct {
		from, to                  time.Time
		requests, seconds, others float64
	}{
		{late.Add(30 * time.Second), late.Add(time.Minute), 2, 0, 1},
		{late.Add(time.Minute), late.Add(time.Hour), 0, 0, 0},
		{early.Add(time.Minute), late, 0, 0, 0},
		{day.Add(10*time.Hour + 20*time.Minute + 5*time.Second), day.Add(10*time.Hour + 25*time.Minute), 0, 300, 0},
	} {
		q := url.Values{"from": {corejson.FormatTime(w.from)}, "to": {corejson.FormatTime(w.to)}}
		if got := e.usage("/v1/agents/"+agent+"/usage", q); num(got[0]["requests"]) != w.requests || num(got[0]["seconds"]) != w.seconds {
			t.Fatalf("agent usage from %s to %s: %v", q.Get("from"), q.Get("to"), got)
		}
		q.Set("bucket", "hour")
		var requests float64
		for _, m := range e.usage("/v1/projects/"+e.project+"/usage", q) {
			requests += num(m["requests"])
		}
		if requests != w.requests+w.others {
			t.Fatalf("project usage from %s to %s: %v requests", q.Get("from"), q.Get("to"), requests)
		}
	}

	project := func(q url.Values) []map[string]any { return e.usage("/v1/projects/"+e.project+"/usage", q) }
	if whole := project(nil); len(whole) != 1 || whole[0]["start"] != nil || num(whole[0]["requests"]) != 4 || num(whole[0]["seconds"]) != 1800 {
		t.Fatalf("project usage %v", whole)
	}
	if m := project(url.Values{"bucket": {"day"}}); len(m) != 1 || m[0]["start"] != corejson.FormatTime(day) || num(m[0]["requests"]) != 4 || m[0]["agent"] != nil || m[0]["model"] != nil ||
		num(m[0]["seconds"]) != 1800 || m[0]["provider"] != nil || m[0]["scope"] != nil || m[0]["costUsd"] != nil {
		t.Fatalf("project usage by day %v", m)
	}

	hours := project(url.Values{"bucket": {"hour"}})
	if len(hours) != 3 || hours[0]["start"] != corejson.FormatTime(day.Add(10*time.Hour)) || hours[1]["start"] != corejson.FormatTime(day.Add(18*time.Hour)) || hours[2]["start"] != corejson.FormatTime(day.Add(19*time.Hour)) {
		t.Fatalf("hour buckets %v", hours)
	}

	m := project(url.Values{"group": {"provider", "model"}})
	if len(m) != 4 || m[0]["model"] != nil || m[1]["model"] != "claude-haiku-5-5" || m[3]["provider"] != "byok" || m[3]["scope"] != "project" ||
		m[1]["scope"] != "deployment" || m[1]["agent"] != nil {
		t.Fatalf("by provider and model %v", m)
	}
	bySession := project(url.Values{"group": {"agent", "session", "mode"}})
	want := map[string]bool{fmt.Sprint(agent, s1, nil, 0): true, fmt.Sprint(agent, s1, "fast", 0): true, fmt.Sprint(agent, s2, nil, 0): true, fmt.Sprint(other, nil, nil, 0): true,
		fmt.Sprint(agent, nil, nil, 1800): true}
	if len(bySession) != len(want) {
		t.Fatalf("by agent, session and mode %v", bySession)
	}
	for _, m := range bySession {
		if !want[fmt.Sprint(m["agent"], m["session"], m["mode"], m["seconds"])] || m["provider"] != nil || m["scope"] != nil {
			t.Fatalf("by agent, session and mode %v", bySession)
		}
	}

	if m := project(url.Values{"agent": {other}, "group": {"agent"}}); len(m) != 1 || m[0]["agent"] != other || num(m[0]["seconds"]) != 0 {
		t.Fatalf("agent filter %v", m)
	}

	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + other}), 204, "")
	if m := project(url.Values{"agent": {other}}); len(m) != 1 || num(m[0]["requests"]) != 1 {
		t.Fatalf("a deleted agent's usage %v", m)
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/usage", path: "/v1/agents/" + other + "/usage"}), 404, "not_found")

	for _, bad := range []struct {
		query url.Values
		field string
	}{
		{url.Values{"bucket": {"week"}}, "bucket"},
		{url.Values{"group": {"day"}}, "group"},
		{url.Values{"agent": {ids.New("agt")}}, "agent"},
		{url.Values{"from": {"yesterday"}}, "from"},
		{url.Values{"from": {corejson.FormatTime(late)}, "to": {corejson.FormatTime(early)}}, "from"},
	} {
		r := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/usage", path: "/v1/projects/" + e.project + "/usage?" + bad.query.Encode()})
		e.want(r, 400, "invalid_request")
		if field := r.json(t)["error"].(map[string]any)["details"].(map[string]any)["field"]; field != bad.field {
			t.Errorf("%v: field %v, want %s", bad.query, field, bad.field)
		}
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}/usage", path: "/v1/sessions/" + ids.New("ses") + "/usage"}), 404, "not_found")
}

func TestProjectUsageTooLarge(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	last := e.clock.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	if _, err := e.db.Exec(e.ctx, `INSERT INTO api_usage (minute, project_id, agent_id, session_id, provider, scope, model, mode, served_speed, report_kind, outcome,
  input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, requests, errors, duration_ms, seconds, vcpu_seconds, gib_seconds)
SELECT $1::timestamptz - make_interval(hours => i), $2, $3, '', 'builtin', 'deployment', 'claude-haiku-5-5', '', '', 'final', 'success', 1, 1, 0, 0, 1, 0, 10, 0, 0, 0
FROM generate_series(0, $4::int) AS i`, last, e.project, agent, usage.MaxRows); err != nil {
		t.Fatal(err)
	}
	query := func(hours int) result {
		q := url.Values{"bucket": {"hour"}, "from": {corejson.FormatTime(last.Add(-time.Duration(hours-1) * time.Hour))}, "to": {corejson.FormatTime(last.Add(time.Hour))}}
		return e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/usage", path: "/v1/projects/" + e.project + "/usage?" + q.Encode()})
	}
	full := query(usage.MaxRows)
	e.want(full, 200, "")
	if m := list(full.json(t)["rows"]); len(m) != usage.MaxRows {
		t.Fatalf("%d hours, want %d", len(m), usage.MaxRows)
	}
	over := query(usage.MaxRows + 1)
	e.want(over, 400, "invalid_request")
	if field := over.json(t)["error"].(map[string]any)["details"].(map[string]any)["field"]; field != "from" {
		t.Fatalf("details.field %v, want from", field)
	}
}

func TestDeleteProjectDeletesItsUsage(t *testing.T) {
	e := newEnv(t)
	admin := e.adminCredential()
	gone := e.createProject(admin, "gone")
	s, at := &usage.Store{DB: e.db, Now: e.clock.Now}, e.clock.Now().Truncate(time.Hour)
	for _, p := range []string{gone, e.project} {
		if err := s.RecordModelCall(e.ctx, usage.ModelCall{ID: "mcall_" + p, At: at, Project: p, Agent: "agt_" + p, Provider: "builtin", Scope: usage.ScopeDeployment, Model: "m",
			ReportKind: usage.ReportFinal}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordSandboxRun(e.ctx, usage.SandboxRun{Project: p, Agent: "agt_" + p, Provider: "builtin", Scope: usage.ScopeDeployment, StartedAt: at.Add(-time.Minute), EndedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + gone, cred: admin}), 204, "")
	for _, table := range []string{"api_usage", "api_usage_records"} {
		var its, others int
		if err := e.db.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE project_id = $1), count(*) FILTER (WHERE project_id = $2) FROM `+table, gone, e.project).Scan(&its, &others); err != nil {
			t.Fatal(err)
		}
		if its != 0 || others != 2 {
			t.Errorf("%s keeps %d rows of the deleted project and %d of the other, want 0 and 2", table, its, others)
		}
	}
}

func TestUsagePermissions(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	mine, other := e.session(agent), e.session(agent)
	p, a, s, o := "/v1/projects/"+e.project+"/usage", "/v1/agents/"+agent+"/usage", "/v1/sessions/"+mine+"/usage", "/v1/sessions/"+other+"/usage"
	mint := func(agents []string, session string, grants ...string) string {
		body := map[string]any{"ttlSeconds": 600, "author": author, "grants": append([]string{}, grants...)}
		switch {
		case session != "":
			body["session"] = session
		case agents != nil:
			body["agents"] = agents
		}
		return e.token("", body)
	}
	for _, c := range []struct {
		name  string
		cred  string
		codes [4]int
	}{
		{"deployment credential", e.cred, [4]int{200, 200, 200, 200}},
		{"agent token", mint([]string{agent}, "", "usage:read"), [4]int{403, 200, 200, 200}},
		{"session token", mint(nil, mine, "usage:read"), [4]int{403, 403, 200, 404}},
		{"agent token without the grant", mint([]string{agent}, "", "files:read"), [4]int{403, 403, 403, 403}},
		{"session token without the grant", mint(nil, mine), [4]int{403, 403, 403, 404}},
	} {
		for i, path := range []string{p, a, s, o} {
			if got := e.try("GET", path, nil, c.cred); got != c.codes[i] {
				t.Errorf("%s: GET %s = %d, want %d", c.name, path, got, c.codes[i])
			}
		}
	}
	elsewhere := e.session(e.createAgent(nil)["id"].(string))
	if got := e.try("GET", "/v1/sessions/"+elsewhere+"/usage", nil, mint([]string{agent}, "", "usage:read")); got != 404 {
		t.Errorf("an agent token: another agent's session usage = %d, want 404", got)
	}
}

func TestSessionSummaryCountsEndedTurns(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	op := fakeadapter.NewOpener(fakeadapter.AllCaps)
	e.startDaemon(agentID, op)
	a, sessionID, c := e.startTurn(agentID, op, "claude-code")
	c.Return(nil)
	a.Emit(fakeadapter.Began(types.OriginUser))
	recorded := func(typ string) (time.Time, bool) {
		evs, _, err := e.store.Log(agentID).Read(e.ctx, eventstore.ReadOptions{Limit: 1000, Filter: eventstore.Filter{SessionID: &sessionID}})
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			if ev.Type == typ {
				at, err := corejson.ParseTime(ev.RecordedAt)
				if err != nil {
					t.Fatal(err)
				}
				return at, true
			}
		}
		return time.Time{}, false
	}
	waitFor(t, "the turn's start", func() bool { _, ok := recorded("session.turn.started"); return ok })
	time.Sleep(200 * time.Millisecond)
	a.Emit(fakeadapter.Over(types.MainThreadID, types.OutcomeCompleted))
	e.waitTurnEnded(agentID, sessionID, 1)
	started, _ := recorded("session.turn.started")
	ended, _ := recorded("session.turn.ended")
	want := ended.Sub(started).Milliseconds()
	var sum map[string]any
	waitFor(t, "the summary's turn totals", func() bool {
		r := e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}", path: "/v1/sessions/" + sessionID})
		e.want(r, 200, "")
		sum = r.json(e.t)["summary"].(map[string]any)
		return num(sum["turns"]) == 1
	})
	if want < 200 || num(sum["turnsDurationMs"]) != float64(want) {
		t.Fatalf("summary after a turn of %v: %v", ended.Sub(started), sum)
	}
	got := e.usage("/v1/sessions/"+sessionID+"/usage", nil)[0]
	if _, ok := got["turns"]; ok || got["turnsDurationMs"] != nil || num(got["requests"]) != 0 {
		t.Fatalf("session usage: %v", got)
	}
}
