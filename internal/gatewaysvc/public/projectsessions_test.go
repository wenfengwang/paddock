// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/paging"
)

func (e *env) otherAgent() string {
	e.t.Helper()
	id := ids.New("agt")
	if _, err := e.ctl.CreateAgent(e.ctx, control.CreateAgent{AgentID: id, ProjectID: testProject, EventID: evt(), Requester: user}); err != nil {
		e.t.Fatalf("create agent: %v", err)
	}
	e.api.mu.Lock()
	e.api.agents[id] = true
	e.api.mu.Unlock()
	return id
}

func (e *env) sessionOf(agent string) string {
	e.t.Helper()
	r := e.do("POST", "/v1/agents/"+agent+"/sessions", `{"harness":"claude-code"}`)
	e.want(r, 200, "")
	return r.session()
}

func (e *env) projectPages(query string) []string {
	e.t.Helper()
	var out []string
	cursor := ""
	for {
		q := query + "&limit=2"
		if cursor != "" {
			q += "&cursor=" + url.QueryEscape(cursor)
		}
		r := e.do("GET", "/v1/projects/"+testProject+"/sessions?"+q, "")
		e.want(r, 200, "")
		for _, s := range r.list() {
			out = append(out, s.(map[string]any)["id"].(string))
		}
		next, _ := r.body["nextCursor"].(string)
		if next == "" {
			return out
		}
		cursor = next
	}
}

func TestProjectSessionListAcrossAgents(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	b, c := e.otherAgent(), e.otherAgent()
	var created []string
	for _, agent := range []string{e.agent, b, c, e.agent, b, c} {
		created = append(created, e.sessionOf(agent))
	}
	newest := slices.Clone(created)
	slices.Reverse(newest)
	if got := e.projectPages("order=createdAt"); !slices.Equal(got, newest) {
		t.Fatalf("created order %v, want %v", got, newest)
	}
	e.startTurn(created[3], "trn_1")
	e.startTurn(created[0], "trn_2")
	got := e.projectPages("order=lastActivityAt")
	if len(got) != 6 || got[0] != created[0] || got[1] != created[3] {
		t.Fatalf("activity order %v", got)
	}
	if got := e.projectPages("agent=" + b + "&agent=" + c); !slices.Equal(got, []string{created[5], created[4], created[2], created[1]}) {
		t.Fatalf("the list of two agents %v", got)
	}
	e.want(e.do("GET", "/v1/projects/"+testProject+"/sessions?agent="+ids.New("agt"), ""), 404, "not_found")
	e.want(e.do("GET", "/v1/projects/"+testProject+"/sessions?cursor=nope", ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/projects/"+testProject+"/sessions?order=activity", ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/projects/"+testProject+"/sessions/watch", ""), 404, "not_found")
	many := make([]string, 101)
	for i := range many {
		many[i] = "agent=" + ids.New("agt")
	}
	e.want(e.do("GET", "/v1/projects/"+testProject+"/sessions?"+strings.Join(many, "&"), ""), 400, "invalid_request")
}

func TestASessionNamesItsSkillsWithoutTheirFiles(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	e.change(`{"skills":{"notes":{"files":{"SKILL.md":"eA=="}},"tone":{"files":{"SKILL.md":"eA=="}}}}`)
	made := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"config":{"skills":{"tone":{"enabled":false},"mine":{"files":{"SKILL.md":"eA=="}}}}}`)
	e.want(made, 200, "")
	id, at := made.session(), "/v1/sessions/"+made.session()
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	one, _ := e.stream(ctx, at+"/watch")
	all, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	first := next(t, one)
	for _, ch := range []<-chan sseFrame{one, all} {
		for next(t, ch).event != "synced" {
		}
	}
	changed := e.do("PATCH", at, `{"metadata":{"a":"1"}}`)
	skills := func(files map[string]any) (list []any) {
		for _, name := range []string{"notes", "tone", "mine"} {
			list = append(list, map[string]any{"name": name, "files": files, "enabled": name != "tone"})
		}
		return list
	}
	for where, session := range map[string]any{
		"a create":                     made.body["session"],
		"a write":                      changed.body,
		"a read":                       e.do("GET", at, "").body,
		"the view":                     e.do("GET", at+"/view", "").body,
		"the agent's list":             e.do("GET", "/v1/agents/"+e.agent+"/sessions", "").list()[0],
		"the project's list":           e.do("GET", "/v1/projects/"+testProject+"/sessions", "").list()[0],
		"the snapshot of the watch":    first.data["session"],
		"a frame of the watch":         sessionFrame(t, one, "")[id],
		"a frame of the agent's watch": sessionFrame(t, all, "")[id],
	} {
		if got := session.(map[string]any)["config"].(map[string]any)["skills"]; !reflect.DeepEqual(got, skills(map[string]any{})) {
			t.Errorf("the session in %s has the skills %v", where, got)
		}
	}
	if got := e.do("GET", at+"/config", "").body["merged"].(map[string]any)["skills"]; !reflect.DeepEqual(got, skills(map[string]any{"SKILL.md": "eA=="})) {
		t.Errorf("the config of the session has the skills %v", got)
	}
}

type explainer struct {
	t     *testing.T
	q     projection.Querier
	plans []string
}

func (x *explainer) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := x.q.Query(ctx, "EXPLAIN "+sql, args...)
	if err != nil {
		return nil, err
	}
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			x.t.Fatal(err)
		}
		plan = append(plan, line)
	}
	rows.Close()
	x.plans = append(x.plans, sql+"\nplan:\n"+strings.Join(plan, "\n"))
	return x.q.Query(ctx, sql, args...)
}

func (x *explainer) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return x.q.QueryRow(ctx, sql, args...)
}

func (x *explainer) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	return x.q.SendBatch(ctx, b)
}

func TestProjectSessionReadsUseTheIndex(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	e.sessionOf(e.agent)
	conn, err := e.db.Pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(e.ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	of := func(l projection.SessionList, activity bool) projection.SessionList {
		l.Activity = activity
		return l
	}
	for _, c := range []struct {
		list  projection.SessionList
		index string
	}{
		{of(projection.ProjectSessions(testProject, nil), true), "gw_sessions_project_activity"},
		{of(projection.ProjectSessions(testProject, []string{e.agent}), false), "gw_sessions_project_created"},
		{of(projection.ProjectSessions(testProject, []string{e.agent}), true), "gw_sessions_project_activity"},
		{of(projection.AgentSessions(e.agent, ""), false), "gw_sessions_agent_created"},
		{of(projection.AgentSessions(e.agent, ""), true), "gw_sessions_agent_activity"},
	} {
		x := &explainer{t: t, q: conn}
		if _, err := c.list.Read(e.ctx, x, paging.TimeID{T: time.Now(), I: "ses_z"}, 50); err != nil {
			t.Fatal(err)
		}
		if len(x.plans) != 1 {
			t.Fatalf("%d queries explained, want 1", len(x.plans))
		}
		if !strings.Contains(x.plans[0], c.index) || strings.Contains(x.plans[0], "gw_events") {
			t.Errorf("want %s:\n%s", c.index, x.plans[0])
		}
	}
}

func TestAgentSessionWatchSkipsTheKillsOfOtherAgents(t *testing.T) {
	e := newEnv(t)
	var agents, sessions []string
	for range 2 {
		e.agent = ids.New("agt")
		e.createAgent(false)
		s := e.session(`{}`)
		e.replay(s, "threads", 0, 0)
		agents, sessions = append(agents, e.agent), append(sessions, s)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	for next(t, ch).event != "synced" {
	}
	for i, s := range sessions {
		e.agent = agents[i]
		e.gone(s)
	}
	for {
		got := sessionFrame(t, ch, "")
		if got[sessions[0]] != nil {
			t.Fatalf("another agent's session reached the watch: %v", got)
		}
		if own := got[sessions[1]]; own != nil && !tasksRun(own) {
			return
		}
	}
}

func TestAgentSessionListAndWatch(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	b := e.otherAgent()
	first := e.sessionOf(e.agent)
	e.sessionOf(b)
	second := e.sessionOf(e.agent)
	r := e.do("GET", "/v1/agents/"+e.agent+"/sessions", "")
	e.want(r, 200, "")
	var got []string
	for _, s := range r.list() {
		got = append(got, s.(map[string]any)["id"].(string))
	}
	if !slices.Equal(got, []string{second, first}) {
		t.Fatalf("the agent's sessions %v", got)
	}
	e.want(e.do("GET", "/v1/agents/"+ids.New("agt")+"/sessions", ""), 404, "not_found")
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/sessions?cursor=nope", ""), 400, "invalid_request")

	narrowed := e.token(first, nil, e.clock.Now().Add(3600e9))
	r = e.do("GET", "/v1/agents/"+e.agent+"/sessions", "", bearer(narrowed))
	e.want(r, 200, "")
	if l := r.list(); len(l) != 1 || l[0].(map[string]any)["id"] != first {
		t.Fatalf("a token narrowed to a session listed %v", l)
	}
	e.want(e.do("GET", "/v1/agents/"+b+"/sessions", "", bearer(narrowed)), 404, "not_found")

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch?limit=0")
	synced := next(t, ch)
	if synced.event != "synced" {
		t.Fatalf("a watch of what changes from now on began with %v", synced)
	}
	watch := cursorOf(synced)
	e.sessionOf(b)
	third := e.sessionOf(e.agent)
	if f := next(t, ch); f.event != "session" || f.data["session"].(map[string]any)["id"] != third {
		t.Fatalf("the agent's new session %v", f)
	}
	e.want(e.do("DELETE", "/v1/sessions/"+first, ""), 204, "")
	if f := next(t, ch); f.event != "sessionDeleted" || f.data["sessionId"] != first {
		t.Fatalf("a deleted session %v", f)
	}

	nctx, ncancel := context.WithCancel(e.ctx)
	defer ncancel()
	nch, _ := e.stream(nctx, "/v1/agents/"+e.agent+"/sessions/watch?since="+url.QueryEscape(watch), bearer(narrowed))
	var seen []string
	for {
		f := next(t, nch)
		if f.event == "synced" {
			break
		}
		seen = append(seen, f.event+":"+f.data["sessionId"].(string))
	}
	if !slices.Equal(seen, []string{"sessionDeleted:" + first}) {
		t.Fatalf("a token narrowed to a session watched %v", seen)
	}
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/sessions/watch?since=nope", ""), 400, "invalid_request")
}

func TestTheWatchOfAnAgentsSessionsBeginsWithTheNewest(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(public.SetSessionsBatch(2))
	e.createAgent(true)
	e.sessionOf(e.otherAgent())
	var all []string
	for range 6 {
		all = append(all, e.sessionOf(e.agent))
	}
	e.want(e.do("DELETE", "/v1/sessions/"+all[4], ""), 204, "")
	e.startTurn(all[1], "trn_1")
	path := "/v1/agents/" + e.agent + "/sessions/watch"
	begin := func(query string, opts ...opt) (<-chan sseFrame, []string, []sseFrame) {
		ctx, cancel := context.WithCancel(e.ctx)
		t.Cleanup(cancel)
		ch, _ := e.stream(ctx, path+query, opts...)
		var shown []string
		var frames []sseFrame
		for {
			f := next(t, ch)
			frames = append(frames, f)
			if f.event == "synced" {
				return ch, shown, frames
			}
			shown = append(shown, f.data["session"].(map[string]any)["id"].(string))
		}
	}
	for _, c := range []struct {
		query string
		want  []string
		more  any
	}{
		{"", []string{all[5], all[3], all[2], all[1], all[0]}, false},
		{"?limit=5", []string{all[5], all[3], all[2], all[1], all[0]}, false},
		{"?limit=4", []string{all[5], all[3], all[2], all[1]}, true},
		{"?limit=1", []string{all[5]}, true},
		{"?limit=0", nil, true},
		{"?limit=3&order=lastActivityAt", []string{all[1], all[5], all[3]}, true},
	} {
		_, got, frames := begin(c.query)
		if more := frames[len(frames)-1].data["hasMore"]; !slices.Equal(got, c.want) || more != c.more {
			t.Errorf("the watch %q began with %v and hasMore %v, want %v and %v", c.query, got, more, c.want, c.more)
		}
	}
	narrowed := e.token(all[2], nil, time.Time{})
	if _, got, frames := begin("?limit=1", bearer(narrowed)); !slices.Equal(got, all[2:3]) || frames[1].data["hasMore"] != false {
		t.Errorf("the watch of a token narrowed to a session began with %v", frames)
	}

	ch, _, frames := begin("?limit=2")
	if _, got, _ := begin("?limit=1&order=lastActivityAt&since=" + url.QueryEscape(cursorOf(frames[0]))); !slices.Equal(got, all[1:2]) {
		t.Errorf("a watch that was cut in its beginning went on with %v", got)
	}
	synced := cursorOf(frames[2])
	e.startTurn(all[0], "trn_2")
	for _, want := range []string{all[0], e.sessionOf(e.agent)} {
		if f := next(t, ch); f.event != "session" || f.data["session"].(map[string]any)["id"] != want {
			t.Fatalf("a change after the beginning came as %v, want the session %s", f, want)
		}
	}
	// What goes on in a session may show otherwise although no event says it: nobody may have heard the daemon meanwhile.
	if _, got, frames := begin("?limit=1&since=" + url.QueryEscape(synced)); len(got) != 3 || !slices.Equal(got[:2], []string{all[1], all[0]}) {
		t.Errorf("a watch after a cursor began with %v", got)
	} else if more, ok := frames[3].data["hasMore"]; ok {
		t.Errorf("a watch after a cursor says hasMore %v", more)
	}
	for query, field := range map[string]string{"?limit=-1": "limit", "?limit=few": "limit", "?order=oldest": "order"} {
		r := e.do("GET", path+query, "")
		e.want(r, 400, "invalid_request")
		if got := r.body["error"].(map[string]any)["details"].(map[string]any)["field"]; got != field {
			t.Errorf("%s was refused for %v", query, got)
		}
	}
}

func TestAgentSessionScope(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	b := e.otherAgent()
	old := []string{e.sessionOf(b), e.sessionOf(b)}
	for range 3 {
		e.sessionOf(e.agent)
	}
	r := e.do("GET", "/v1/agents/"+e.agent+"/sessions?limit=1", "")
	e.want(r, 200, "")
	page, _ := r.body["nextCursor"].(string)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch?limit=0")
	watch := cursorOf(next(t, ch))
	e.want(e.do("GET", "/v1/agents/"+b+"/sessions?cursor="+url.QueryEscape(page), ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/agents/"+b+"/sessions/watch?since="+url.QueryEscape(watch), ""), 400, "invalid_request")
	r = e.do("GET", "/v1/agents/"+b+"/sessions?limit=1", "")
	e.want(r, 200, "")
	page, _ = r.body["nextCursor"].(string)
	r = e.do("GET", "/v1/agents/"+b+"/sessions?cursor="+url.QueryEscape(page), "")
	e.want(r, 200, "")
	if l := r.list(); len(l) != 1 || l[0].(map[string]any)["id"] != old[0] {
		t.Fatalf("the agent's second page %v, want %v", l, old[0])
	}

	set := e.token("", nil, e.clock.Now().Add(3600e9))
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/sessions", "", bearer(set)), 200, "")
	e.want(e.do("GET", "/v1/agents/"+b+"/sessions", "", bearer(set)), 404, "not_found")
	e.want(e.do("GET", "/v1/agents/"+b+"/sessions/watch", "", bearer(set)), 404, "not_found")

	e.api.mu.Lock()
	e.api.answer = apierror.Forbidden("the credential may not perform agents.read here")
	e.api.mu.Unlock()
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/sessions", ""), 403, "forbidden")
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/sessions/watch", ""), 403, "forbidden")
	e.api.mu.Lock()
	e.api.answer = nil
	e.api.mu.Unlock()

	wctx, wcancel := context.WithCancel(e.ctx)
	defer wcancel()
	wch, _ := e.stream(wctx, "/v1/agents/"+b+"/sessions/watch?limit=0")
	if f := next(t, wch); f.event != "synced" {
		t.Fatalf("watch began with %v", f)
	}
	if _, err := e.ctl.DeleteAgent(e.ctx, b, evt(), user); err != nil {
		t.Fatal(err)
	}
	for {
		f := next(t, wch)
		if f.event == "sessionDeleted" {
			continue
		}
		if f.event != "end" || f.data["reason"] != "deleted" {
			t.Fatalf("the watch of a deleted agent sent %v", f)
		}
		break
	}
	e.want(e.do("GET", "/v1/agents/"+b+"/sessions", ""), 404, "not_found")
	e.want(e.do("GET", "/v1/agents/"+b+"/sessions/watch", ""), 404, "not_found")
}

func TestProjectListSkipsADeletedAgentsSessions(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	b := e.otherAgent()
	mine := e.sessionOf(e.agent)
	gone := []string{e.sessionOf(b), e.sessionOf(b)}
	if got := e.projectPages(""); !slices.Equal(got, []string{gone[1], gone[0], mine}) {
		t.Fatalf("before the delete %v", got)
	}
	var before int64
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT max(last_seq) FROM gw_sessions WHERE agent_id = $1`, b).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.DeleteAgent(e.ctx, b, evt(), user); err != nil {
		t.Fatal(err)
	}
	for _, order := range []string{"createdAt", "lastActivityAt"} {
		if got := e.projectPages("order=" + order); !slices.Equal(got, []string{mine}) {
			t.Fatalf("after the delete, by %s: %v", order, got)
		}
	}
	var after int64
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT max(last_seq) FROM gw_sessions WHERE agent_id = $1`, b).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("the agent's deletion wrote its sessions: last_seq %d -> %d", before, after)
	}
}

func TestAgentMetadataPushesNoSessionFrames(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	for next(t, ch).event != "synced" {
	}
	e.agentEvent("agent.metadata.updated", `{"changes":{"team":{"to":"a"}}}`)
	e.agentEvent("agent.sandbox.woke", `{"trigger":"message"}`)
	sentinel := e.session(`{}`)
	for {
		f := next(t, ch)
		if f.event != "session" {
			continue
		}
		id := f.data["session"].(map[string]any)["id"]
		if id == s {
			t.Fatalf("an agent metadata update or a wake pushed %v", id)
		}
		if id == sentinel {
			return
		}
	}
}
