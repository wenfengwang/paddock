// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../../api/fixtures/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type reply struct {
	status  int
	fixture string
}

type fixtureServer struct {
	t      *testing.T
	routes map[string]reply
	got    []string
	bodies map[string]string
}

func (f *fixtureServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := r.Method + " " + r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		route += "?" + r.URL.RawQuery
	}
	f.got = append(f.got, route)
	b, _ := io.ReadAll(r.Body)
	f.bodies[route] = string(b)
	rep, ok := f.routes[route]
	if !ok {
		f.t.Errorf("unexpected %s", route)
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if rep.fixture == "" {
		w.WriteHeader(rep.status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rep.status)
	if name, ok := strings.CutPrefix(rep.fixture, "page:"); ok {
		w.Write([]byte(`{"data":[` + string(fixture(f.t, name)) + `],"nextCursor":null}`))
		return
	}
	w.Write(fixture(f.t, rep.fixture))
}

func newFixtureClient(t *testing.T, routes map[string]reply) (*Client, *fixtureServer) {
	t.Helper()
	f := &fixtureServer{t: t, routes: routes, bodies: map[string]string{}}
	return newTestClient(t, f, Options{MaxRetries: Ptr(0)}), f
}

func TestProjectGetUpdateAndNotEmptyDelete(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{
		"GET /v1/projects/prj_1":    {200, "Project/project.json"},
		"PATCH /v1/projects/prj_1":  {200, "Project/project.json"},
		"DELETE /v1/projects/prj_1": {409, "ErrorResponse/project-not-empty.json"},
	})
	ctx := context.Background()
	p, err := c.Project("prj_1").Get(ctx)
	if err != nil || p.ID == "" || p.Name == "" {
		t.Fatalf("get %+v %v", p, err)
	}
	if _, err := c.Project("prj_1").Update(ctx, UpdateProjectRequest{Name: "renamed"}); err != nil {
		t.Fatal(err)
	}
	if f.bodies["PATCH /v1/projects/prj_1"] != `{"name":"renamed"}` {
		t.Errorf("update body %s", f.bodies["PATCH /v1/projects/prj_1"])
	}
	err = c.Project("prj_1").Delete(ctx)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Code != ErrorCodeConflict || apiErr.Reason != "project_not_empty" ||
		apiErr.Retryable || !slices.Equal(apiErr.Details.Contents, []Content{ContentAgents, ContentSandboxProviders}) {
		t.Fatalf("delete %+v", err)
	}
}

func TestTemplateDeletes(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{
		"DELETE /v1/projects/prj_1/templates/t":            {204, ""},
		"DELETE /v1/projects/prj_1/templates/t/versions/2": {409, "ErrorResponse/invalid-field.json"},
	})
	ctx := context.Background()
	if err := c.Project("prj_1").Templates.Delete(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	var apiErr *APIError
	if err := c.Project("prj_1").Templates.DeleteVersion(ctx, "t", 2); !errors.As(err, &apiErr) || apiErr.Status != 409 {
		t.Fatalf("delete version %v", err)
	}
	if len(f.got) != 2 {
		t.Errorf("routes %q", f.got)
	}
}

func TestATemplateVersionIsItsBundleAndWhatChanged(t *testing.T) {
	var parts map[string]string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mr, err := r.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		parts = map[string]string{}
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(p)
			parts[p.FormName()] = string(b)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"version":` + string(fixture(t, "TemplateVersion/version.json")) + `,"created":true}`))
	}), Options{})
	for _, tc := range []struct {
		message string
		want    map[string]string
	}{
		{"", map[string]string{"bundle": "tar"}},
		{"Answer in Spanish", map[string]string{"bundle": "tar", "message": "Answer in Spanish"}},
	} {
		v, err := c.Project("prj_1").Templates.CreateVersion(t.Context(), "t", CreateVersionRequest{Bundle: []byte("tar"), Message: tc.message})
		if err != nil || !v.Created {
			t.Fatalf("create %+v %v", v, err)
		}
		if !maps.Equal(parts, tc.want) {
			t.Errorf("message %q: parts %q", tc.message, parts)
		}
	}
}

func TestAgentReadModelAndFields(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{
		"GET /v1/agents/agt_1":           {200, "Agent/from-template.json"},
		"PATCH /v1/agents/agt_1":         {200, "Agent/bare.json"},
		"POST /v1/projects/prj_1/agents": {400, "ErrorResponse/missing-secrets.json"},
		"POST /v1/agents/agt_1/template": {200, "Agent/from-template.json"},
	})
	ctx := context.Background()
	want := new(Agent)
	if err := json.Unmarshal(fixture(t, "Agent/from-template.json"), want); err != nil {
		t.Fatal(err)
	}
	agt := c.Agent("agt_1")
	a, err := agt.Get(ctx)
	if err != nil || a.Sandbox.State != want.Sandbox.State || a.Sandbox.IdleSleepSeconds != want.Sandbox.IdleSleepSeconds ||
		(a.IdleSleepSeconds == nil) != (want.IdleSleepSeconds == nil) {
		t.Fatalf("get %+v %v", a, err)
	}
	if _, err := agt.Update(ctx, UpdateAgentRequest{IdleSleepSeconds: Set(int64(400)), SandboxProvider: Set("sbp_1")}); err != nil {
		t.Fatal(err)
	}
	if b := f.bodies["PATCH /v1/agents/agt_1"]; b != `{"sandboxProvider":"sbp_1","idleSleepSeconds":400}` {
		t.Errorf("update body %s", b)
	}
	if _, err := agt.Update(ctx, UpdateAgentRequest{IdleSleepSeconds: Null[int64]()}); err != nil {
		t.Fatal(err)
	}
	if b := f.bodies["PATCH /v1/agents/agt_1"]; b != `{"idleSleepSeconds":null}` {
		t.Errorf("null update body %s", b)
	}
	_, err = c.Project("prj_1").Agents.Create(ctx, CreateAgentRequest{Template: Ptr("t@1"), IdleSleepSeconds: Ptr(int64(600)),
		Secrets: map[string]AgentSecretInput{"GITHUB_TOKEN": {Value: "v", Hosts: &[]SecretHost{{Host: "api.github.com"}}}}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != ErrorCodeInvalidRequest || !slices.Equal(apiErr.Details.Missing, []string{"SLACK_WEBHOOK", "ZENDESK_TOKEN"}) {
		t.Fatalf("create %v", err)
	}
	body := f.bodies["POST /v1/projects/prj_1/agents"]
	if !strings.Contains(body, `"secrets":{"GITHUB_TOKEN":{"value":"v","hosts":[{"host":"api.github.com"}]}}`) || !strings.Contains(body, `"idleSleepSeconds":600`) {
		t.Errorf("create body %s", body)
	}
}

func TestAgentSecrets(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{
		"PUT /v1/agents/agt_1/secrets/GITHUB_TOKEN":    {200, "SecretInfo/bound.json"},
		"DELETE /v1/agents/agt_1/secrets/GITHUB_TOKEN": {409, "ErrorResponse/invalid-field.json"},
	})
	ctx := context.Background()
	host := SecretHost{Host: "github.com", Auth: Ptr(SecretHostAuthBasic), Username: Ptr("x-access-token")}
	s, err := c.Agent("agt_1").Secrets.Set(ctx, "GITHUB_TOKEN", AgentSecretInput{Value: "ghp", Hosts: &[]SecretHost{host}})
	if err != nil || s.Name != "GITHUB_TOKEN" || len(s.Hosts) != 2 {
		t.Fatalf("set %+v %v", s, err)
	}
	if b := f.bodies["PUT /v1/agents/agt_1/secrets/GITHUB_TOKEN"]; !strings.Contains(b, `"value":"ghp"`) || !strings.Contains(b, `"auth":"basic"`) {
		t.Errorf("set body %s", b)
	}
	var apiErr *APIError
	if err := c.Agent("agt_1").Secrets.Delete(ctx, "GITHUB_TOKEN"); !errors.As(err, &apiErr) || apiErr.Status != 409 {
		t.Fatalf("delete %v", err)
	}
}

func TestConfigLayers(t *testing.T) {
	const agt, ses = "PATCH /v1/agents/agt_1/config", "PATCH /v1/sessions/ses_1/config"
	c, f := newFixtureClient(t, map[string]reply{
		"GET /v1/agents/agt_1/config":   {200, "ConfigLayers/agent.json"},
		agt:                             {200, "ConfigLayers/agent.json"},
		agt + "?resetSessions=true":     {200, "ConfigLayers/agent.json"},
		"GET /v1/sessions/ses_1/config": {200, "ConfigLayers/session.json"},
		ses:                             {200, "ConfigLayers/session.json"},
	})
	ctx := context.Background()
	agent, session := c.Agent("agt_1").Config, c.Session("ses_1").Config
	if l, err := agent.Get(ctx); err != nil || l.Session != nil {
		t.Fatalf("the agent's config %+v %v", l, err)
	}
	if l, err := session.Get(ctx); err != nil || l.Session == nil {
		t.Fatalf("the session's config %+v %v", l, err)
	}
	for _, w := range []struct {
		route, body string
		write       func() (*ConfigLayers, error)
	}{
		{agt, `{"model":"claude-opus-5-5"}`, func() (*ConfigLayers, error) {
			return agent.Update(ctx, ConfigPatch{Model: Set("claude-opus-5-5")})
		}},
		{agt + "?resetSessions=true", `{"model":null}`, func() (*ConfigLayers, error) {
			return agent.ResetSessions().Update(ctx, ConfigPatch{Model: Null[string]()})
		}},
		{agt, `{"mcpServers":{"github":{"kind":"http","url":"https://api.githubcopilot.com/mcp/","headers":null}}}`, func() (*ConfigLayers, error) {
			return agent.MCPServers.Set(ctx, "github", MCPServerInput{HTTP: &HttpMCPServerInput{Kind: "http", URL: "https://api.githubcopilot.com/mcp/"}})
		}},
		{agt, `{"plugins":{"fmt":{"source":"fmt@acme"}}}`, func() (*ConfigLayers, error) {
			return agent.Plugins.Set(ctx, "fmt", PluginInput{Source: Ptr("fmt@acme")})
		}},
		{agt, `{"skills":{"review":{"files":{"SKILL.md":"IyBSZXZpZXc="}}}}`, func() (*ConfigLayers, error) {
			return agent.Skills.Set(ctx, "review", SkillInput{Files: map[string][]byte{"SKILL.md": []byte("# Review")}})
		}},
		{agt + "?resetSessions=true", `{"marketplaces":{"acme":{"source":"acme/plugins"}}}`, func() (*ConfigLayers, error) {
			return agent.ResetSessions().Marketplaces.Set(ctx, "acme", MarketplaceInput{Source: "acme/plugins"})
		}},
		{agt, `{"plugins":{"fmt":null}}`, func() (*ConfigLayers, error) { return agent.Plugins.Remove(ctx, "fmt") }},
		{agt, `{"model":"m","mcpServers":{"docs":{"enabled":true},"github":null}}`, func() (*ConfigLayers, error) {
			on := &MCPServerEntryInput{EnabledOnly: &EnabledInput{Enabled: true}}
			return agent.Update(ctx, ConfigPatch{Model: Set("m"), MCPServers: map[string]*MCPServerEntryInput{"github": nil, "docs": on}})
		}},
		{ses, `{"mcpServers":{"github":{"enabled":false}}}`, func() (*ConfigLayers, error) {
			return session.MCPServers.SetEnabled(ctx, "github", false)
		}},
		{ses, `{"askUserTimeout":600}`, func() (*ConfigLayers, error) {
			return session.Update(ctx, ConfigPatch{AskUserTimeout: Set(int64(600))})
		}},
	} {
		l, err := w.write()
		if err != nil || (l.Session != nil) != (w.route == ses) {
			t.Fatalf("%s: %+v %v", w.body, l, err)
		}
		if route := f.got[len(f.got)-1]; route != w.route || f.bodies[route] != w.body {
			t.Errorf("sent %s %s\nwant %s %s", route, f.bodies[route], w.route, w.body)
		}
	}
}

func TestTokenGrants(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{"POST /v1/projects/prj_1/tokens": {200, "ClientToken/agents.json"}})
	tok, err := c.Project("prj_1").Tokens.Create(context.Background(), CreateClientTokenRequest{Agents: []string{"agt_1", "agt_2"},
		Grants: []Grant{GrantSessionsManage, GrantFilesRead}, TTLSeconds: Ptr(int64(600))})
	if err != nil || tok.Token == "" || len(tok.Grants) == 0 || len(tok.Agents) != 2 {
		t.Fatalf("token %+v %v", tok, err)
	}
	if b := f.bodies["POST /v1/projects/prj_1/tokens"]; !strings.Contains(b, `"agents":["agt_1","agt_2"],"session":null`) ||
		!strings.Contains(b, `"grants":["sessions:manage","files:read"]`) {
		t.Errorf("body %s", b)
	}
	var apiErr *APIError
	sessions := c.Project("prj_1").Sessions
	if _, err := sessions.ListPage(context.Background(), SessionListOptions{Agents: []string{}}); !errors.As(err, &apiErr) || apiErr.Code != ErrorCodeInvalidRequest {
		t.Errorf("a session list of an empty agent set: %v", err)
	}
}

func TestSessionRoutes(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{
		"POST /v1/agents/agt_1/sessions":                     {200, "CreateSessionResult/found.json"},
		"POST /v1/sessions/ses_1/messages":                   {202, "SendReceipt/sent.json"},
		"POST /v1/sessions/ses_1/stop":                       {202, "SendReceipt/sent.json"},
		"POST /v1/sessions/ses_1/questions/evt_1/answer":     {200, "SendReceipt/sent.json"},
		"GET /v1/sessions/ses_1/events?types=message.queued": {200, "page:Event/session-run-ended.json"},
		"GET /v1/agents/agt_1/events?after=3":                {200, "page:Event/session-config-updated.json"},
	})
	ctx := context.Background()
	ses := c.Session("ses_1")
	r, err := c.Agent("agt_1").Sessions.Create(ctx, CreateSessionRequest{ExternalID: Ptr("thread_7f3"), Message: &SessionMessage{Text: "hi"}})
	if err != nil || r.Created || r.Session.ExternalID == nil || *r.Session.ExternalID != "thread_7f3" {
		t.Fatalf("create %+v %v", r, err)
	}
	var created CreateSessionRequest
	json.Unmarshal([]byte(f.bodies["POST /v1/agents/agt_1/sessions"]), &created)
	if created.Message == nil || created.Message.MessageID == nil || !idPattern.MatchString(*created.Message.MessageID) {
		t.Errorf("create body %s", f.bodies["POST /v1/agents/agt_1/sessions"])
	}
	sent, err := ses.Send(ctx, SessionMessage{Text: "more"})
	if err != nil || sent.MessageID == "" || sent.SessionID == "" {
		t.Fatalf("send %+v %v", sent, err)
	}
	if _, err := ses.Stop(ctx, StopRequest{Target: &StopTarget{TaskID: Ptr("tsk_1")}}); err != nil {
		t.Fatal(err)
	}
	if b := f.bodies["POST /v1/sessions/ses_1/stop"]; !strings.Contains(b, `"target":{"taskId":"tsk_1"}`) {
		t.Errorf("stop body %s", b)
	}
	q, err := ses.Answer(ctx, "evt_1", AnswerRequest{Dismiss: Ptr(true)})
	if err != nil || q.MessageID == "" {
		t.Fatalf("answer %+v %v", q, err)
	}
	if b := f.bodies["POST /v1/sessions/ses_1/questions/evt_1/answer"]; !regexp.MustCompile(`"messageId":"msg_[0-9a-z]{26}"`).MatchString(b) {
		t.Errorf("answer body %s", b)
	}
	if p, err := ses.Events.ListPage(ctx, EventListOptions{Types: []EventType{EventTypeMessageQueued}}); err != nil || len(p.Data) != 1 {
		t.Fatalf("session events %+v %v", p, err)
	}
	if p, err := c.Agent("agt_1").Events.ListPage(ctx, EventListOptions{After: 3}); err != nil || len(p.Data) != 1 {
		t.Fatalf("agent events %+v %v", p, err)
	}
	if got := f.got[len(f.got)-2:]; !slices.Equal(got, []string{"GET /v1/sessions/ses_1/events?types=message.queued", "GET /v1/agents/agt_1/events?after=3"}) {
		t.Errorf("event routes %q", got)
	}
}

func TestAgentSecretList(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{
		"GET /v1/agents/agt_1/secrets?limit=2": {200, "page:SecretInfo/bound.json"},
		"GET /v1/agents/agt_1/secrets":         {200, "page:SecretInfo/plain.json"},
	})
	ctx := context.Background()
	p, err := c.Agent("agt_1").Secrets.ListPage(ctx, ListOptions{Limit: 2})
	if err != nil || len(p.Data) != 1 || p.Data[0].Name != "GITHUB_TOKEN" || len(p.Data[0].Hosts) != 2 ||
		p.Data[0].Hosts[1].Auth == nil || *p.Data[0].Hosts[1].Auth != SecretHostAuthBasic {
		t.Fatalf("page %+v %v", p, err)
	}
	var names []string
	for s, err := range c.Agent("agt_1").Secrets.List(ctx, ListOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		if s.Hosts != nil {
			t.Errorf("plain secret with hosts %+v", s)
		}
		names = append(names, s.Name)
	}
	if len(names) != 1 || len(f.got) != 2 {
		t.Errorf("names %q routes %q", names, f.got)
	}
}

func TestSessionEventPages(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{
		"GET /v1/sessions/ses_1/events?after=7": {200, "page:Event/session-run-ended.json"},
	})
	var seqs []int64
	for e, err := range c.Session("ses_1").Events.List(context.Background(), EventListOptions{After: 7}) {
		if err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, e.Seq)
	}
	if !slices.Equal(seqs, []int64{2051}) || !slices.Equal(f.got, []string{"GET /v1/sessions/ses_1/events?after=7"}) {
		t.Errorf("seqs %v routes %q", seqs, f.got)
	}
}

func compactFixture(t *testing.T, name string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, fixture(t, name)); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestStreamRoutes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture string
		seq     int64
		path    string
		stream  func(*Client) iter.Seq2[StreamFrame, error]
	}{
		{"agent", "Event/session-config-updated.json", 1042, "/v1/agents/agt_1/stream", func(c *Client) iter.Seq2[StreamFrame, error] {
			return c.Agent("agt_1").Events.Stream(context.Background(), StreamOptions{Types: []EventType{EventTypeSessionConfigUpdated}})
		}},
		{"session", "Event/session-run-ended.json", 2051, "/v1/sessions/ses_1/stream", func(c *Client) iter.Seq2[StreamFrame, error] {
			return c.Session("ses_1").Events.Stream(context.Background(), StreamOptions{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &sseServer{plays: []func(io.Writer, http.Flusher){func(w io.Writer, _ http.Flusher) {
				frame(w, "event", tc.seq, compactFixture(t, tc.fixture))
				frame(w, "synced", 0, fmt.Sprintf(`{"seq":%d}`, tc.seq))
				frame(w, "end", 0, `{"reason":"deleted"}`)
			}}}
			c := newTestClient(t, s, Options{})
			var kinds []StreamFrameKind
			for f, err := range tc.stream(c) {
				if err != nil {
					t.Fatal(err)
				}
				kinds = append(kinds, f.Kind)
				switch f.Kind {
				case StreamFrameEvent:
					if f.Event.Seq != tc.seq || f.Event.SessionID == nil {
						t.Errorf("event %+v", f.Event)
					}
				case StreamFrameSynced:
					if f.Seq != tc.seq {
						t.Errorf("synced %d", f.Seq)
					}
				case StreamFrameEnd:
					if f.Reason != StreamEndReasonDeleted {
						t.Errorf("end %q", f.Reason)
					}
				}
			}
			if !slices.Equal(kinds, []StreamFrameKind{StreamFrameEvent, StreamFrameSynced, StreamFrameEnd}) {
				t.Errorf("kinds %q", kinds)
			}
			if !slices.Equal(s.paths, []string{tc.path}) {
				t.Errorf("paths %q", s.paths)
			}
		})
	}
}
