// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func errOf[T any](_ T, err error) error { return err }

func TestEveryMethodSendsItsRoute(t *testing.T) {
	var got []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, strings.TrimSpace(r.Method+" "+strings.TrimPrefix(r.URL.RequestURI(), "/v1")+" "+string(b)))
		writeJSON(w, 200, map[string]any{"data": []any{}, "nextCursor": nil})
	}), Options{})
	ctx := t.Context()
	page := ListOptions{Limit: 2, Cursor: "c/1"}
	projects, project, agent, session := c.Projects, c.Project("prj_1"), c.Agent("agt_1"), c.Session("ses_1")
	id := Ptr("msg_1")
	for _, tc := range []struct {
		want string
		call func() error
	}{
		{`POST /projects {"name":"n"}`, func() error { return errOf(projects.Create(ctx, CreateProjectRequest{Name: "n"})) }},
		{`GET /projects?cursor=c%2F1&limit=2`, func() error { return errOf(projects.ListPage(ctx, page)) }},
		{`GET /projects`, func() error { return errOf(Collect(projects.List(ctx, ListOptions{}))) }},
		{`GET /projects/a%2Fb`, func() error { return errOf(c.Project("a/b").Get(ctx)) }},
		{`PATCH /projects/prj_1 {"name":"m"}`, func() error { return errOf(project.Update(ctx, UpdateProjectRequest{Name: "m"})) }},
		{`DELETE /projects/prj_1`, func() error { return project.Delete(ctx) }},
		{`GET /projects/prj_1/agents?limit=2`, func() error { return errOf(project.Agents.ListPage(ctx, AgentListOptions{ListOptions{Limit: 2}})) }},
		{`GET /projects/prj_1/agents`, func() error { return errOf(Collect(project.Agents.List(ctx, AgentListOptions{}))) }},
		{`GET /projects/prj_1/templates?cursor=c%2F1&limit=2`, func() error { return errOf(project.Templates.ListPage(ctx, page)) }},
		{`GET /projects/prj_1/templates`, func() error { return errOf(Collect(project.Templates.List(ctx, ListOptions{}))) }},
		{`GET /projects/prj_1/templates/a%20b`, func() error { return errOf(project.Templates.Get(ctx, "a b")) }},
		{`GET /projects/prj_1/templates/t/versions?limit=2`, func() error { return errOf(project.Templates.ListVersionsPage(ctx, "t", ListOptions{Limit: 2})) }},
		{`GET /projects/prj_1/templates/t/versions`, func() error { return errOf(Collect(project.Templates.ListVersions(ctx, "t", ListOptions{}))) }},
		{`GET /projects/prj_1/templates/t/versions/3`, func() error { return errOf(project.Templates.GetVersion(ctx, "t", 3)) }},
		{`GET /projects/prj_1/templates/t/versions/3/definition?limit=2`, func() error { return errOf(project.Templates.ListFilesPage(ctx, "t", 3, ListOptions{Limit: 2})) }},
		{`GET /projects/prj_1/templates/t/versions/3/definition/a%20b/c.md`, func() error { return errOf(project.Templates.ReadFile(ctx, "t", 3, "a b/c.md")) }},
		{`DELETE /projects/prj_1/templates/t`, func() error { return project.Templates.Delete(ctx, "t") }},
		{`DELETE /projects/prj_1/templates/t/versions/3`, func() error { return project.Templates.DeleteVersion(ctx, "t", 3) }},
		{`GET /projects/prj_1/models?limit=2`, func() error { return errOf(project.Models.ListPage(ctx, ListOptions{Limit: 2})) }},
		{`GET /projects/prj_1/models`, func() error { return errOf(Collect(project.Models.List(ctx, ListOptions{}))) }},
		{`GET /projects/prj_1/sessions?agent=a1&agent=a2&cursor=c%2F1&limit=2&order=lastActivityAt`, func() error {
			return errOf(project.Sessions.ListPage(ctx, SessionListOptions{ListOptions: page, Agents: []string{"a1", "a2"}, Order: SessionsByLastActivityAt}))
		}},
		{`GET /projects/prj_1/sessions`, func() error { return errOf(Collect(project.Sessions.List(ctx, SessionListOptions{}))) }},
		{`POST /projects/prj_1/tokens {"agents":["agt_1"],"session":null,"author":{"id":"","name":null},"grants":[],"ttlSeconds":null}`, func() error {
			return errOf(project.Tokens.Create(ctx, CreateClientTokenRequest{Agents: []string{"agt_1"}}))
		}},
		{`GET /projects/prj_1/model-providers?limit=2`, func() error { return errOf(project.ModelProviders.ListPage(ctx, ListOptions{Limit: 2})) }},
		{`GET /projects/prj_1/model-providers`, func() error { return errOf(Collect(project.ModelProviders.List(ctx, ListOptions{}))) }},
		{`GET /projects/prj_1/model-providers/p`, func() error { return errOf(project.ModelProviders.Get(ctx, "p")) }},
		{`DELETE /projects/prj_1/model-providers/p`, func() error { return project.ModelProviders.Delete(ctx, "p") }},
		{`POST /projects/prj_1/model-providers/p/test {"testModel":"m"}`, func() error {
			return errOf(project.ModelProviders.Test(ctx, "p", TestProviderRequest{TestModel: Ptr("m")}))
		}},
		{`GET /projects/prj_1/sandbox-providers`, func() error { return errOf(project.SandboxProviders.ListPage(ctx)) }},
		{`GET /projects/prj_1/sandbox-providers`, func() error { return errOf(Collect(project.SandboxProviders.List(ctx))) }},
		{`GET /projects/prj_1/sandbox-providers/sbp_1`, func() error { return errOf(project.SandboxProviders.Get(ctx, "sbp_1")) }},
		{`DELETE /projects/prj_1/sandbox-providers/sbp_1`, func() error { return project.SandboxProviders.Delete(ctx, "sbp_1") }},
		{`GET /agents/agt_1`, func() error { return errOf(agent.Get(ctx)) }},
		{`GET /agents/agt_1/harnesses`, func() error { return errOf(agent.Harnesses(ctx)) }},
		{`PATCH /agents/agt_1 {"idleSleepSeconds":null}`, func() error {
			return errOf(agent.Update(ctx, UpdateAgentRequest{IdleSleepSeconds: Null[int64]()}))
		}},
		{`DELETE /agents/agt_1`, func() error { return agent.Delete(ctx) }},
		{`POST /agents/agt_1/sandbox/recreate`, func() error { return agent.RecreateSandbox(ctx) }},
		{`POST /agents/agt_1/fork {"sandboxProvider":"s"}`, func() error { return errOf(agent.Fork(ctx, ForkRequest{SandboxProvider: Ptr("s")})) }},
		{`GET /agents/agt_1/secrets?limit=2`, func() error { return errOf(agent.Secrets.ListPage(ctx, ListOptions{Limit: 2})) }},
		{`GET /agents/agt_1/secrets`, func() error { return errOf(Collect(agent.Secrets.List(ctx, ListOptions{}))) }},
		{`PUT /agents/agt_1/secrets/KEY {"value":"v"}`, func() error { return errOf(agent.Secrets.Set(ctx, "KEY", AgentSecretInput{Value: "v"})) }},
		{`DELETE /agents/agt_1/secrets/KEY`, func() error { return agent.Secrets.Delete(ctx, "KEY") }},
		{`GET /agents/agt_1/commits?limit=2`, func() error { return errOf(agent.Commits.ListPage(ctx, ListOptions{Limit: 2})) }},
		{`GET /agents/agt_1/commits`, func() error { return errOf(Collect(agent.Commits.List(ctx, ListOptions{}))) }},
		{`GET /agents/agt_1/definition?limit=2`, func() error { return errOf(agent.Definition.ListPage(ctx, ListOptions{Limit: 2})) }},
		{`GET /agents/agt_1/commits/abcdef1`, func() error { return errOf(agent.Commits.Get(ctx, "abcdef1")) }},
		{`POST /agents/agt_1/commits {"message":null,"files":{},"revert":"abcdef1","parent":null}`, func() error { return errOf(agent.Commits.Revert(ctx, "abcdef1")) }},
		{`GET /agents/agt_1/models?limit=2`, func() error { return errOf(agent.Models.ListPage(ctx, ListOptions{Limit: 2})) }},
		{`GET /agents/agt_1/sessions?limit=2&order=createdAt`, func() error {
			return errOf(agent.Sessions.ListPage(ctx, AgentSessionListOptions{ListOptions: ListOptions{Limit: 2}, Order: SessionsByCreatedAt}))
		}},
		{`GET /agents/agt_1/sessions`, func() error { return errOf(Collect(agent.Sessions.List(ctx, AgentSessionListOptions{}))) }},
		{`PUT /agents/agt_1/terminals/t1 {"command":[],"cwd":"/","env":{},"cols":null,"rows":null}`, func() error {
			return errOf(agent.Terminals.Open(ctx, "t1", OpenTerminalRequest{Cwd: Ptr("/")}))
		}},
		{`GET /agents/agt_1/terminals`, func() error { return errOf(agent.Terminals.List(ctx)) }},
		{`GET /agents/agt_1/terminals/t1`, func() error { return errOf(agent.Terminals.Get(ctx, "t1")) }},
		{`DELETE /agents/agt_1/terminals/t1`, func() error { return agent.Terminals.Close(ctx, "t1") }},
		{`GET /agents/agt_1/inbox?limit=2`, func() error { return errOf(agent.Inbox.ListPage(ctx, ListOptions{Limit: 2})) }},
		{`GET /agents/agt_1/inbox`, func() error { return errOf(Collect(agent.Inbox.List(ctx, ListOptions{}))) }},
		{`GET /agents/agt_1/inbox/g/events?limit=2&status=failed`, func() error {
			return errOf(agent.Inbox.EventsPage(ctx, "g", InboxEventListOptions{ListOptions: ListOptions{Limit: 2}, Status: InboxEventStatusFailed}))
		}},
		{`GET /agents/agt_1/inbox/g/events`, func() error { return errOf(Collect(agent.Inbox.Events(ctx, "g", InboxEventListOptions{}))) }},
		{`POST /agents/agt_1/inbox/g/rerun {"event":2}`, func() error {
			return errOf(agent.Inbox.Rerun(ctx, "g", RerunInboxRequest{Event: Ptr(int64(2))}))
		}},
		{`GET /sessions/ses_1`, func() error { return errOf(session.Get(ctx)) }},
		{`GET /sessions/ses_1/view?turns=3`, func() error { return errOf(session.View(ctx, ViewOptions{Turns: 3})) }},
		{`PATCH /sessions/ses_1 {"metadata":{"a":null}}`, func() error {
			return errOf(session.Update(ctx, UpdateMetadataRequest{Metadata: map[string]any{"a": nil}}))
		}},
		{`DELETE /sessions/ses_1`, func() error { return session.Delete(ctx) }},
		{`POST /sessions/ses_1/stop {"messageId":"msg_1","target":null,"cancelQueued":null}`, func() error { return errOf(session.Stop(ctx, StopRequest{MessageID: id})) }},
		{`POST /sessions/ses_1/compact {"messageId":"msg_1"}`, func() error { return errOf(session.Compact(ctx, ControlRequest{MessageID: id})) }},
		{`POST /sessions/ses_1/questions/q1/answer {"dismiss":true,"messageId":"msg_1"}`, func() error {
			return errOf(session.Answer(ctx, "q1", AnswerRequest{Dismiss: Ptr(true), MessageID: id}))
		}},
		{`GET /sessions/ses_1/history?cursor=c%2F1&limit=2&threadId=th`, func() error {
			return errOf(session.HistoryPage(ctx, HistoryOptions{ListOptions: page, ThreadID: "th"}))
		}},
		{`GET /sessions/ses_1/history`, func() error { return errOf(Collect(session.History(ctx, HistoryOptions{}))) }},
		{`GET /sessions/ses_1/turns/t1`, func() error { return errOf(session.GetTurn(ctx, "t1")) }},
		{`GET /sessions/ses_1/threads?limit=2`, func() error { return errOf(session.ThreadsPage(ctx, ListOptions{Limit: 2})) }},
		{`GET /sessions/ses_1/threads`, func() error { return errOf(Collect(session.Threads(ctx, ListOptions{}))) }},
		{`GET /sessions/ses_1/threads/main`, func() error { return errOf(session.GetThread(ctx, "main")) }},
		{`GET /sessions/ses_1/tasks?limit=2`, func() error { return errOf(session.TasksPage(ctx, ListOptions{Limit: 2})) }},
		{`GET /sessions/ses_1/tasks`, func() error { return errOf(Collect(session.Tasks(ctx, ListOptions{}))) }},
		{`GET /sessions/ses_1/tasks/k1`, func() error { return errOf(session.GetTask(ctx, "k1")) }},
		{`GET /sessions/ses_1/usage`, func() error { return errOf(session.Usage(ctx, UsageQuery{})) }},
	} {
		got = nil
		if err := tc.call(); err != nil || strings.Join(got, "\n") != tc.want {
			t.Errorf("sent %s %v, want %s", got, err, tc.want)
		}
	}
}

func TestAnEmptyListOfAgentsIsNotEveryAgent(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("sent %s", r.URL) }), Options{})
	_, sessions := c.Project("prj_1").Sessions.ListPage(t.Context(), SessionListOptions{Agents: []string{}})
	_, usage := c.Project("prj_1").Usage(t.Context(), ProjectUsageQuery{Agents: []string{}})
	for _, err := range []error{sessions, usage} {
		if want := "name at least one agent, or leave Agents nil for every agent of the project"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %s", err, want)
		}
	}
}
