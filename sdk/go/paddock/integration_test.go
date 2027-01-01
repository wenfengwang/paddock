// SPDX-License-Identifier: Apache-2.0

//go:build integration

package paddock

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func integrationClient(t *testing.T, opts Options) *Client {
	t.Helper()
	base, key := os.Getenv("PADDOCK_INTEGRATION_URL"), os.Getenv("PADDOCK_INTEGRATION_CREDENTIAL")
	if base == "" || key == "" {
		t.Skip("set PADDOCK_INTEGRATION_URL and PADDOCK_INTEGRATION_CREDENTIAL, as scripts/sdk-integration.sh does")
	}
	opts.BaseURL = base
	if opts.Credential == "" && opts.CredentialFunc == nil {
		opts.Credential = key
	}
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func project(c *Client) *ProjectHandle {
	return c.Project(os.Getenv("PADDOCK_INTEGRATION_PROJECT"))
}

func wantConflict(t *testing.T, err error, reason string) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != ErrorCodeConflict || apiErr.Reason != reason {
		t.Fatalf("err %v, want conflict(%s)", err, reason)
	}
}

func wantCode(t *testing.T, err error, code ErrorCode) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != code {
		t.Fatalf("err %v, want %s", err, code)
	}
}

func wantField(t *testing.T, err error, field string) {
	t.Helper()
	var refused *APIError
	if !errors.As(err, &refused) || refused.Status != 400 || refused.Code != ErrorCodeInvalidRequest || refused.Details.Field == nil || *refused.Details.Field != field {
		t.Errorf("err %v, want 400 for %s", err, field)
	}
}

func bareAgent(t *testing.T, c *Client) *Agent {
	t.Helper()
	ctx := context.Background()
	id := NewAgentID()
	a, err := project(c).Agents.Create(ctx, CreateAgentRequest{ID: &id, Metadata: map[string]any{"suite": "go"}})
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != id || a.Template != nil {
		t.Fatalf("agent %+v", a)
	}
	t.Cleanup(func() { c.Agent(a.ID).Delete(context.Background()) })
	return a
}

func testBundle(t *testing.T, name, instructions string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, body string }{
		{"AGENTS.md", instructions},
		{"paddock.yaml", "name: " + name + "\nharness: claude-code\ninstructions: AGENTS.md\nconfig:\n  model: claude-sonnet-5-5\n"},
	} {
		tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(f.body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestIntegrationAgentsAndTemplates(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx := context.Background()
	name := "it-" + strings.ToLower(NewAgentID()[20:])
	v, err := project(c).Templates.CreateVersion(ctx, name, CreateVersionRequest{Bundle: testBundle(t, name, "Answer briefly.\n")})
	if err != nil {
		t.Fatal(err)
	}
	if !v.Created || v.Version.Version != 1 {
		t.Fatalf("version %+v", v)
	}
	again, err := project(c).Templates.CreateVersion(ctx, name, CreateVersionRequest{Bundle: testBundle(t, name, "Answer briefly.\n")})
	if err != nil || again.Created || again.Version.Version != 1 {
		t.Fatalf("the same bundle again %+v %v", again, err)
	}
	ref := name + "@1"
	a, err := project(c).Agents.Create(ctx, CreateAgentRequest{Template: &ref})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Agent(a.ID).Delete(context.Background()) })
	if a.Template == nil || *a.Template != (TemplateRef{Name: name, Version: 1, Latest: 1}) || a.Commit == "" || !a.SelfEdit {
		t.Fatalf("agent %+v", a)
	}
	latest, err := project(c).Agents.Create(ctx, CreateAgentRequest{Template: &name})
	if err != nil || latest.Template == nil || latest.Template.Version != 1 {
		t.Fatalf("a bare template name: %+v %v", latest, err)
	}
	t.Cleanup(func() { c.Agent(latest.ID).Delete(context.Background()) })

	bare := bareAgent(t, c)
	got, err := c.Agent(bare.ID).Get(ctx)
	if err != nil || got.Metadata["suite"] != "go" || got.Sandbox.State == "" {
		t.Fatalf("get %+v %v", got, err)
	}
	upd, err := c.Agent(bare.ID).Update(ctx, UpdateAgentRequest{Metadata: Set(map[string]any{"suite": nil, "owner": "ada"})})
	if err != nil || upd.Metadata["owner"] != "ada" || upd.Metadata["suite"] != nil {
		t.Fatalf("update %+v %v", upd, err)
	}
	fixed, err := project(c).Agents.Create(ctx, CreateAgentRequest{SelfEdit: Ptr(false)})
	if err != nil || fixed.SelfEdit {
		t.Fatalf("create an agent that cannot change itself %+v %v", fixed, err)
	}
	t.Cleanup(func() { c.Agent(fixed.ID).Delete(context.Background()) })
	if upd, err := c.Agent(fixed.ID).Update(ctx, UpdateAgentRequest{SelfEdit: Set(true)}); err != nil || !upd.SelfEdit {
		t.Fatalf("let the agent change itself %+v %v", upd, err)
	}
	_, err = c.Agent(fixed.ID).Update(ctx, UpdateAgentRequest{SelfEdit: Null[bool]()})
	wantCode(t, err, ErrorCodeInvalidRequest)
	cfg, err := c.Agent(bare.ID).Config.Update(ctx, ConfigPatch{Model: Set("claude-opus-5-5")})
	if err != nil || cfg.Agent.Model == nil || *cfg.Agent.Model != "claude-opus-5-5" {
		t.Fatalf("config %+v %v", cfg, err)
	}
	found := false
	for ag, err := range project(c).Agents.List(ctx, AgentListOptions{ListOptions: ListOptions{Limit: 1}}) {
		if err != nil {
			t.Fatal(err)
		}
		found = found || ag.ID == bare.ID
	}
	if !found {
		t.Error("the list misses the agent")
	}
	if err := project(c).Templates.Delete(ctx, name); err != nil {
		t.Fatalf("delete a template with agents: %v", err)
	}
	if got, err := c.Agent(a.ID).Get(ctx); err != nil || got.Template == nil || *got.Template != (TemplateRef{Name: name, Version: 1, Latest: 1}) {
		t.Fatalf("an agent whose template is deleted %+v %v", got, err)
	}
	wantCode(t, c.Agent(bare.ID).RecreateSandbox(ctx), ErrorCodeConflict)
}

func TestIntegrationCollect(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx := context.Background()
	a := bareAgent(t, c)
	want := []string{"PAGE_A", "PAGE_B", "PAGE_C"}
	for _, name := range want {
		if _, err := c.Agent(a.ID).Secrets.Set(ctx, name, AgentSecretInput{Value: "v"}); err != nil {
			t.Fatal(err)
		}
	}
	secrets, err := Collect(c.Agent(a.ID).Secrets.List(ctx, ListOptions{Limit: 1}))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range secrets {
		got = append(got, s.Name)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("secrets %v, want %v", got, want)
	}
}

func TestIntegrationProjects(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx := context.Background()
	id := os.Getenv("PADDOCK_INTEGRATION_PROJECT")
	var ids []string
	for p, err := range c.Projects.List(ctx, ListOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.ID)
	}
	if len(ids) != 1 || ids[0] != id {
		t.Fatalf("the key's projects %v, want %s", ids, id)
	}
	if p, err := c.Project(id).Get(ctx); err != nil || p.ID != id {
		t.Fatalf("get %+v %v", p, err)
	}
	if _, err := project(c).Templates.ListPage(ctx, ListOptions{}); err != nil {
		t.Fatal(err)
	}
	other := c.Project("prj_01jexample00000000000000000")
	_, err := other.Get(ctx)
	wantCode(t, err, ErrorCodeForbidden)
	_, err = other.Templates.ListPage(ctx, ListOptions{})
	wantCode(t, err, ErrorCodeForbidden)
	_, err = other.Agents.Create(ctx, CreateAgentRequest{})
	wantCode(t, err, ErrorCodeForbidden)
	_, err = c.Projects.Create(ctx, CreateProjectRequest{Name: "another"})
	wantCode(t, err, ErrorCodeForbidden)
	wantCode(t, c.Project(id).Delete(ctx), ErrorCodeForbidden)
}

func TestIntegrationSandboxProviders(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx := context.Background()
	secret := "e2b_go_integration_secret"
	e2b := func(in any) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	config := func(p *SandboxProvider) *E2BProviderConfig {
		t.Helper()
		c, err := p.DecodeConfig()
		if err != nil {
			t.Fatal(err)
		}
		return c.(*E2BProviderConfig)
	}
	name := fmt.Sprintf("go-%d", time.Now().UnixNano())
	sp, err := project(c).SandboxProviders.Create(ctx, CreateSandboxProviderRequest{Name: name, Kind: CreateSandboxProviderRequestKindE2b,
		Config: e2b(E2BProviderConfigInput{APIKey: secret, Image: "base"})})
	if err != nil {
		t.Fatal(err)
	}
	if cfg := config(sp); !strings.HasPrefix(sp.ID, "sbp_") || sp.Name != name || sp.Kind != SandboxProviderKindE2b || cfg.Image != "base" || cfg.Domain != "e2b.app" {
		t.Fatalf("created %+v", sp)
	}
	_, err = project(c).SandboxProviders.Create(ctx, CreateSandboxProviderRequest{Name: name, Kind: CreateSandboxProviderRequestKindE2b,
		Config: e2b(E2BProviderConfigInput{APIKey: secret, Image: "base"})})
	var conflict *APIError
	if !errors.As(err, &conflict) || conflict.Code != ErrorCodeConflict || conflict.Reason != "name_exists" {
		t.Fatalf("a second %s: %v", name, err)
	}
	noKey := func(v any) {
		t.Helper()
		raw, _ := json.Marshal(v)
		if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "apiKey") {
			t.Fatalf("a sandbox provider shows its key: %s", raw)
		}
	}
	noKey(sp)
	_, err = project(c).SandboxProviders.Create(ctx, CreateSandboxProviderRequest{Name: name + "-2", Kind: CreateSandboxProviderRequestKindE2b, Config: e2b(map[string]any{"apiKey": secret})})
	wantCode(t, err, ErrorCodeInvalidRequest)
	var found bool
	for p, err := range project(c).SandboxProviders.List(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		noKey(p)
		found = found || p.ID == sp.ID
	}
	if !found {
		t.Fatalf("%s not listed", sp.ID)
	}
	got, err := project(c).SandboxProviders.Get(ctx, sp.ID)
	if err != nil {
		t.Fatal(err)
	}
	noKey(got)
	up, err := project(c).SandboxProviders.Update(ctx, sp.ID, UpdateSandboxProviderRequest{Kind: UpdateSandboxProviderRequestKindE2b,
		Config: e2b(E2BProviderConfigUpdate{Image: Set("next")})})
	if err != nil || config(up).Image != "next" || config(up).Domain != "e2b.app" {
		t.Fatalf("updated %+v %v", up, err)
	}
	noKey(up)
	renamed, err := project(c).SandboxProviders.Update(ctx, sp.ID, UpdateSandboxProviderRequest{Name: Ptr(name + "-renamed"), Kind: UpdateSandboxProviderRequestKindE2b,
		Config: e2b(E2BProviderConfigUpdate{})})
	if err != nil || renamed.Name != name+"-renamed" || config(renamed).Image != "next" {
		t.Fatalf("renamed %+v %v", renamed, err)
	}
	if got, err := project(c).SandboxProviders.Get(ctx, sp.ID); err != nil || got.Name != name+"-renamed" {
		t.Fatalf("get after rename %+v %v", got, err)
	}
	_, err = project(c).SandboxProviders.Get(ctx, "builtin")
	wantCode(t, err, ErrorCodeNotFound)
	if err := project(c).SandboxProviders.Delete(ctx, sp.ID); err != nil {
		t.Fatal(err)
	}
	_, err = project(c).SandboxProviders.Get(ctx, sp.ID)
	wantCode(t, err, ErrorCodeNotFound)
}

func TestIntegrationSessionsSendsAndQuestions(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx := context.Background()
	a := bareAgent(t, c)
	_, err := c.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{})
	wantCode(t, err, ErrorCodeInvalidRequest)
	if _, err := c.Agent(a.ID).Files.Write(ctx, "app/README.md", strings.NewReader("app")); err != nil {
		t.Fatal(err)
	}
	res, err := c.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{ExternalID: Ptr("thread_1"), Harness: Ptr("claude-code"), Cwd: Ptr("app"), Metadata: map[string]any{"title": "one"}})
	if err != nil || !res.Created || res.MessageID != nil || res.Session.ExternalID == nil || *res.Session.ExternalID != "thread_1" || res.Session.Harness != "claude-code" {
		t.Fatalf("session %+v %v", res, err)
	}
	s := res.Session
	again, err := c.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{ExternalID: Ptr("thread_1"), Harness: Ptr("codex")})
	if err != nil || again.Created || again.Session.ID != s.ID || again.Session.Harness != "claude-code" {
		t.Fatalf("a taken key %+v %v", again, err)
	}

	send := SessionMessage{MessageID: Ptr(NewMessageID()), Text: "Fix the login bug"}
	r1, err := c.Session(s.ID).Send(ctx, send)
	if err != nil || r1.SessionID != s.ID || r1.MessageID != *send.MessageID {
		t.Fatalf("send %+v %v", r1, err)
	}
	r2, err := c.Session(s.ID).Send(ctx, send)
	if err != nil || *r2 != *r1 {
		t.Fatalf("the same message again %+v %v", r2, err)
	}
	send.Text = "something else"
	_, err = c.Session(s.ID).Send(ctx, send)
	wantConflict(t, err, "message_id_exists")

	created, err := c.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{Harness: Ptr("codex"), Message: &SessionMessage{Text: "hi"}})
	if err != nil || !created.Created || created.Session.ID == s.ID || created.MessageID == nil || !strings.HasPrefix(*created.MessageID, "msg_") {
		t.Fatalf("a create with its first message %+v %v", created, err)
	}

	got, err := c.Session(s.ID).Get(ctx)
	if err != nil || got.Metadata["title"] != "one" {
		t.Fatalf("get %+v %v", got, err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		snap, err := c.Session(s.ID).View(ctx, ViewOptions{Turns: 1})
		if err != nil {
			t.Fatal(err)
		}
		live := snap.Live
		if live != nil && live.CheckedAt != "" && live.Facts.Model != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the harness's live facts were never reported: %+v", live)
		}
	}
	if got.Deleted {
		t.Fatalf("get %+v %v", got, err)
	}
	if _, err := c.Session(s.ID).Update(ctx, UpdateMetadataRequest{Metadata: map[string]any{"title": "two"}}); err != nil {
		t.Fatal(err)
	}
	upd, err := c.Session(s.ID).Config.Update(ctx, ConfigPatch{AskUserTimeout: Set(int64(600))})
	if err != nil || upd.Session == nil || upd.Session.AskUserTimeout == nil || *upd.Session.AskUserTimeout != 600 || upd.Merged.AskUserTimeout == nil || *upd.Merged.AskUserTimeout != 600 {
		t.Fatalf("config %+v %v", upd, err)
	}
	stop, err := c.Session(s.ID).Stop(ctx, StopRequest{})
	if err != nil || stop.SessionID != s.ID || !strings.HasPrefix(stop.MessageID, "msg_") {
		t.Fatalf("stop %+v %v", stop, err)
	}
	for _, r := range []func() (*SendReceipt, error){
		func() (*SendReceipt, error) {
			return c.Session(s.ID).Stop(ctx, StopRequest{Target: &StopTarget{ThreadID: Ptr("thr-none")}})
		},
		func() (*SendReceipt, error) {
			return c.Session(s.ID).Stop(ctx, StopRequest{Target: &StopTarget{TaskID: Ptr("task-none")}})
		},
	} {
		if stop, err := r(); err != nil || stop.SessionID != s.ID || !strings.HasPrefix(stop.MessageID, "msg_") {
			t.Fatalf("targeted stop %+v %v", stop, err)
		}
	}
	_, err = c.Session(s.ID).Stop(ctx, StopRequest{Target: &StopTarget{ThreadID: Ptr("main")}})
	wantCode(t, err, ErrorCodeInvalidRequest)
	_, err = c.Session(s.ID).Answer(ctx, "evt_01jexample00000000000000000", AnswerRequest{Dismiss: Ptr(true)})
	wantCode(t, err, ErrorCodeNotFound)

	n := 0
	for ss, err := range c.Project(a.ProjectID).Sessions.List(ctx, SessionListOptions{Agents: []string{a.ID}}) {
		if err != nil {
			t.Fatalf("list %+v %v", ss, err)
		}
		n++
	}
	if n != 2 {
		t.Errorf("%d sessions listed", n)
	}
	if err := c.Session(created.Session.ID).Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if d, err := c.Session(created.Session.ID).Get(ctx); err != nil || !d.Deleted {
		t.Fatalf("deleted %+v %v", d, err)
	}

	queued := 0
	for ev, err := range c.Session(s.ID).Events.List(ctx, EventListOptions{Types: []EventType{EventTypeMessageQueued}, Limit: 1}) {
		if err != nil {
			t.Fatal(err)
		}
		d, err := ev.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := d.(*MessageQueuedData); !ok {
			t.Fatalf("data %T", d)
		}
		queued++
	}
	if queued != 4 {
		t.Errorf("%d message.queued in the session, want the send and the three stops", queued)
	}
}

func pendingQuestion(t *testing.T, c *Client, sessionID string) PendingQuestion {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		var asked []PendingQuestion
		answered := map[string]bool{}
		for e, err := range c.Session(sessionID).Events.List(context.Background(), EventListOptions{Types: []EventType{EventTypeSessionQuestionAsked, EventTypeSessionQuestionAnswered}}) {
			if err != nil {
				t.Fatal(err)
			}
			d, err := e.Decode()
			if err != nil {
				t.Fatal(err)
			}
			switch d := d.(type) {
			case *SessionQuestionAskedData:
				asked = append(asked, PendingQuestion{ID: e.ID, ThreadID: *e.ThreadID, TurnID: *e.TurnID, Questions: d.Questions})
			case *SessionQuestionAnsweredData:
				answered[d.QuestionID] = true
			}
		}
		for _, q := range asked {
			if !answered[q.ID] {
				return q
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no question pending in %s", sessionID)
	return PendingQuestion{}
}

func TestIntegrationQuestions(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	a := bareAgent(t, c)
	created, err := c.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{Harness: Ptr("claude-code"), Message: &SessionMessage{Text: "ask"}})
	if err != nil {
		t.Fatal(err)
	}
	r := SendReceipt{SessionID: created.Session.ID}
	q := pendingQuestion(t, c, r.SessionID)
	if len(q.Questions) != 2 || q.Questions[0].ID != "q1" || !strings.HasPrefix(q.ID, "evt_") {
		t.Fatalf("pending %+v", q)
	}
	_, err = c.Session(r.SessionID).Answer(ctx, q.ID, AnswerRequest{Dismiss: Ptr(true), Answers: &map[string]QuestionAnswer{"q1": {OptionIDs: []string{"pg"}}}})
	wantCode(t, err, ErrorCodeInvalidRequest)
	_, err = c.Session(r.SessionID).Answer(ctx, q.ID, AnswerRequest{Answers: &map[string]QuestionAnswer{"q1": {OptionIDs: []string{"oracle"}}}})
	wantCode(t, err, ErrorCodeInvalidRequest)
	answer := AnswerRequest{MessageID: Ptr(NewMessageID()), Answers: &map[string]QuestionAnswer{
		"q1": {OptionIDs: []string{"my"}}, "q2": {Text: Ptr("no")}}}
	first, err := c.Session(r.SessionID).Answer(ctx, q.ID, answer)
	if err != nil || first.MessageID != *answer.MessageID || first.SessionID != r.SessionID {
		t.Fatalf("answer %+v %v", first, err)
	}
	again, err := c.Session(r.SessionID).Answer(ctx, q.ID, answer)
	if err != nil || *again != *first {
		t.Fatalf("a repeated answer %+v %v, want the first receipt", again, err)
	}
	got := watchQuestion(t, c, r.SessionID, q.ID, ItemStateAnswered)
	if len(got.Answers["q1"].OptionIDs) == 0 || got.Answers["q1"].OptionIDs[0] != "my" {
		t.Fatalf("answered %+v", got)
	}
	answers := 0
	for e, err := range c.Session(r.SessionID).Events.List(ctx, EventListOptions{Types: []EventType{EventTypeSessionQuestionAnswered}}) {
		if err != nil {
			t.Fatal(err)
		}
		answers++
		d, _ := e.Decode()
		if got := d.(*SessionQuestionAnsweredData).MessageID; got == nil || *got != *answer.MessageID {
			t.Fatalf("answered event %+v", d)
		}
	}
	if answers != 1 {
		t.Fatalf("%d answers recorded, want 1", answers)
	}
	_, err = c.Session(r.SessionID).Answer(ctx, q.ID, AnswerRequest{Dismiss: Ptr(true)})
	wantConflict(t, err, "question_not_pending")

	reply := ""
	for f, err := range c.Session(r.SessionID).Events.Stream(ctx, StreamOptions{Types: []EventType{EventTypeMessageCreated}}) {
		if err != nil {
			t.Fatal(err)
		}
		if f.Kind != StreamFrameEvent {
			continue
		}
		d, err := f.Event.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if m := d.(*MessageCreatedData).Message; m.Kind == MessageKindAssistantText && strings.HasPrefix(m.Text, "answered") {
			reply = m.Text
			break
		}
	}
	if !strings.Contains(reply, `"my"`) {
		t.Fatalf("the harness got %q", reply)
	}

	if _, err := c.Session(r.SessionID).Send(ctx, SessionMessage{Text: "ask"}); err != nil {
		t.Fatal(err)
	}
	q2 := pendingQuestion(t, c, r.SessionID)
	if q2.ID == q.ID {
		t.Fatal("the first request is still pending")
	}
	_, err = c.Session(r.SessionID).Answer(ctx, q2.ID, AnswerRequest{MessageID: answer.MessageID, Dismiss: Ptr(true)})
	wantConflict(t, err, "message_id_exists")
	if _, err := c.Session(r.SessionID).Answer(ctx, q2.ID, AnswerRequest{Dismiss: Ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if got := watchQuestion(t, c, r.SessionID, q2.ID, ItemStateDismissed); len(got.Answers["q1"].OptionIDs) != 0 {
		t.Fatalf("dismissed %+v", got)
	}
}

func watchQuestion(t *testing.T, c *Client, sessionID, questionID string, want ItemState) *ItemAnswer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for u, err := range c.Session(sessionID).Watch(ctx, WatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		var items []Item
		switch {
		case u.Snapshot != nil:
			for _, turn := range u.Snapshot.Session.Turns {
				items = append(items, turn.Items...)
			}
		case u.Item != nil:
			items = append(items, u.Item.Item)
		}
		for _, it := range items {
			if it.ID == questionID && it.Type == EventTypeSessionQuestionAsked && it.State == want {
				return it.Answer
			}
		}
	}
	t.Fatalf("question %s never became %s on the watch", questionID, want)
	return nil
}

type dropFirstResponse struct {
	dropped atomic.Bool
	base    http.RoundTripper
}

func (d *dropFirstResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := d.base.RoundTrip(r)
	if err == nil && r.Method == http.MethodPost && d.dropped.CompareAndSwap(false, true) {
		resp.Body.Close()
		return nil, errors.New("the response was lost")
	}
	return resp, err
}

func TestIntegrationStopCancelQueued(t *testing.T) {
	c := integrationClient(t, Options{})
	task := &StopTarget{TaskID: Ptr("bg-none")}
	for _, tc := range []struct {
		name string
		stop StopRequest
		want EventType
	}{
		{"default", StopRequest{}, EventTypeMessageCancelled},
		{"cancel", StopRequest{CancelQueued: Ptr(true)}, EventTypeMessageCancelled},
		{"keep", StopRequest{CancelQueued: Ptr(false)}, EventTypeMessageAccepted},
		{"target default", StopRequest{Target: task}, EventTypeMessageAccepted},
		{"target keep", StopRequest{Target: task, CancelQueued: Ptr(false)}, EventTypeMessageAccepted},
		{"target cancel", StopRequest{Target: task, CancelQueued: Ptr(true)}, EventTypeMessageCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			a := bareAgent(t, c)
			created, err := c.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{Harness: Ptr("claude-code"), Message: &SessionMessage{Text: "hold"}})
			if err != nil {
				t.Fatal(err)
			}
			ses := c.Session(created.Session.ID)
			fate := func(typ []EventType, id string) EventType {
				deadline := time.Now().Add(2 * time.Minute)
				for {
					page, err := ses.Events.ListPage(ctx, EventListOptions{Types: typ})
					if err != nil {
						t.Fatal(err)
					}
					for _, e := range page.Data {
						var d struct {
							MessageID string `json:"messageId"`
						}
						if err := json.Unmarshal(e.Data, &d); err != nil {
							t.Fatal(err)
						}
						if id == "" || d.MessageID == id {
							return e.Type
						}
					}
					if time.Now().After(deadline) {
						t.Fatalf("no %v for %q", typ, id)
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
			fate([]EventType{EventTypeSessionTurnStarted}, "")
			queued := NewMessageID()
			if _, err := ses.Send(ctx, SessionMessage{MessageID: &queued, Text: "after"}); err != nil {
				t.Fatal(err)
			}
			if _, err := ses.Stop(ctx, tc.stop); err != nil {
				t.Fatal(err)
			}
			if _, err := ses.Stop(ctx, StopRequest{CancelQueued: Ptr(false)}); err != nil {
				t.Fatal(err)
			}
			if got := fate([]EventType{EventTypeMessageAccepted, EventTypeMessageCancelled}, queued); got != tc.want {
				t.Fatalf("the queued message got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestIntegrationTheFirstSendRetried(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx := context.Background()
	a := bareAgent(t, c)
	drop := &dropFirstResponse{base: http.DefaultTransport}
	lossy := integrationClient(t, Options{HTTPClient: &http.Client{Transport: drop}})
	lossy.t.backoff = func(int, time.Duration) time.Duration { return time.Millisecond }
	r, err := lossy.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{ExternalID: Ptr("thread_7f3"), Harness: Ptr("claude-code"), Message: &SessionMessage{Text: "Fix the login bug"}})
	if err != nil || !drop.dropped.Load() || !strings.HasPrefix(r.Session.ID, "ses_") {
		t.Fatalf("result %+v %v, dropped %v", r, err, drop.dropped.Load())
	}
	sessions, err := c.Project(a.ProjectID).Sessions.ListPage(ctx, SessionListOptions{Agents: []string{a.ID}})
	if err != nil || len(sessions.Data) != 1 {
		t.Fatalf("sessions %+v %v", sessions, err)
	}
	p, err := c.Agent(a.ID).Events.ListPage(ctx, EventListOptions{Types: []EventType{EventTypeMessageQueued}})
	if err != nil || len(p.Data) != 1 {
		t.Fatalf("queued %+v %v", p, err)
	}
	sctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for f, err := range c.Session(r.Session.ID).Events.Stream(sctx, StreamOptions{Types: []EventType{EventTypeSessionTurnEnded}}) {
		if err != nil {
			t.Fatal(err)
		}
		if f.Kind == StreamFrameEvent {
			break
		}
	}
	accepted, err := c.Session(r.Session.ID).Events.ListPage(ctx, EventListOptions{Types: []EventType{EventTypeMessageAccepted}})
	if err != nil || len(accepted.Data) != 1 {
		t.Fatalf("accepted %+v %v", accepted, err)
	}
	d, err := accepted.Data[0].Decode()
	if err != nil || d.(*MessageAcceptedData).MessageID != *r.MessageID {
		t.Fatalf("accepted %+v %v, want %s", d, err, *r.MessageID)
	}
	created, err := c.Session(r.Session.ID).Events.ListPage(ctx, EventListOptions{Types: []EventType{EventTypeMessageCreated}})
	if err != nil {
		t.Fatal(err)
	}
	echoes := 0
	for _, e := range created.Data {
		d, err := e.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if m := d.(*MessageCreatedData).Message; m.Kind == MessageKindAssistantText && m.Text == "echo: Fix the login bug" {
			echoes++
		}
	}
	if echoes != 1 {
		t.Fatalf("the harness answered the message %d times", echoes)
	}
}

func TestIntegrationStreamResumes(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx := context.Background()
	a := bareAgent(t, c)
	sRes, err := c.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{Harness: Ptr("claude-code")})
	if err != nil {
		t.Fatal(err)
	}
	s := sRes.Session
	if _, err := c.Session(s.ID).Send(ctx, SessionMessage{Text: "one"}); err != nil {
		t.Fatal(err)
	}

	head, err := c.Agent(a.ID).Events.ListPage(ctx, EventListOptions{Backward: true, Limit: 1})
	if err != nil || len(head.Data) != 1 {
		t.Fatalf("head %+v %v", head, err)
	}
	headSeq := head.Data[0].Seq

	sctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var seen []int64
	var synced int64
	for f, err := range c.Agent(a.ID).Events.Stream(sctx, StreamOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		if f.Kind == StreamFrameEvent {
			seen = append(seen, f.Event.Seq)
		}
		if f.Kind == StreamFrameSynced {
			synced = f.Seq
			break
		}
	}
	if synced < headSeq || len(seen) != int(synced) || seen[0] != 1 || seen[len(seen)-1] != synced {
		t.Fatalf("replay %v, synced at %d, head %d", seen, synced, headSeq)
	}

	if _, err := c.Session(s.ID).Send(ctx, SessionMessage{Text: "two"}); err != nil {
		t.Fatal(err)
	}
	var after []EventType
	for f, err := range c.Session(s.ID).Events.Stream(sctx, StreamOptions{After: synced}) {
		if err != nil {
			t.Fatal(err)
		}
		if f.Kind == StreamFrameEvent {
			if f.Event.Seq <= synced {
				t.Fatalf("repeated seq %d", f.Event.Seq)
			}
			after = append(after, f.Event.Type)
		}
		if f.Kind == StreamFrameSynced {
			break
		}
	}
	if !slices.Contains(after, EventTypeMessageQueued) {
		t.Fatalf("after the resume %v", after)
	}

	tok, err := c.Project(a.ProjectID).Tokens.Create(ctx, CreateClientTokenRequest{TTLSeconds: Ptr(int64(600)), Session: &s.ID,
		Author: Author{ID: "usr_1", Name: Ptr("Ada")}, Grants: []Grant{GrantSessionsSend}})
	if err != nil || !strings.HasPrefix(tok.ID, "tok_") || tok.Session == nil || !slices.Equal(tok.Agents, []string{a.ID}) {
		t.Fatalf("token %+v %v", tok, err)
	}
	for _, req := range []CreateClientTokenRequest{{}, {Agents: []string{a.ID}, Session: &s.ID}} {
		_, err := c.Project(a.ProjectID).Tokens.Create(ctx, req)
		wantField(t, err, "agents")
	}
	var issued atomic.Int32
	browser := integrationClient(t, Options{CredentialFunc: func(context.Context) (string, error) {
		issued.Add(1)
		return tok.Token, nil
	}})
	if got, err := browser.Session(s.ID).Get(ctx); err != nil || got.ID != s.ID {
		t.Fatalf("a token's read %+v %v", got, err)
	}
	if _, err := browser.Session(s.ID).Send(ctx, SessionMessage{Text: "from the browser"}); err != nil {
		t.Fatal(err)
	}
	_, err = browser.Project(a.ProjectID).Tokens.Create(ctx, CreateClientTokenRequest{Agents: []string{a.ID}, TTLSeconds: Ptr(int64(60))})
	wantCode(t, err, ErrorCodeForbidden)
	_, err = browser.Session(s.ID).Events.ListPage(ctx, EventListOptions{})
	wantCode(t, err, ErrorCodeForbidden)
	p, err := c.Session(s.ID).Events.ListPage(ctx, EventListOptions{Types: []EventType{EventTypeMessageQueued}})
	if err == nil {
		p.Data = slices.DeleteFunc(p.Data, func(e Event) bool { return e.Actor.Kind != ActorKindUser })
	}
	if err != nil || len(p.Data) != 1 || *p.Data[0].Actor.ID != "usr_1" {
		t.Fatalf("the browser's message %+v %v", p, err)
	}
	if issued.Load() < 4 {
		t.Errorf("the credential was asked %d times", issued.Load())
	}
}

func TestIntegrationFilesAndSandbox(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	a := bareAgent(t, c)

	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	changes := make(chan FileWatchEvent, 16)
	go func() {
		defer close(changes)
		for ev, err := range c.Agent(a.ID).Files.Watch(watchCtx, "") {
			if err != nil {
				return
			}
			changes <- ev
		}
	}()

	e, err := c.Agent(a.ID).Files.Write(ctx, "notes/a.txt", strings.NewReader("hello, world"))
	if err != nil || e.Path != "/home/user/workspace/notes/a.txt" || e.Size != 12 || e.Type != FileEntryTypeFile {
		t.Fatalf("write %+v %v", e, err)
	}
	if b, err := c.Agent(a.ID).Files.Read(ctx, "notes/a.txt", ReadOptions{}); err != nil || string(b.Data) != "hello, world" {
		t.Fatalf("read %+v %v", b, err)
	}
	if b, err := c.Agent(a.ID).Files.Read(ctx, "notes/a.txt", ReadOptions{Range: ByteRange(7, 11)}); err != nil || string(b.Data) != "world" || b.Size != 12 {
		t.Fatalf("ranged read %+v %v", b, err)
	}
	_, err = c.Agent(a.ID).Files.Read(ctx, "notes/a.txt", ReadOptions{Range: ByteRange(100, 104)})
	wantCode(t, err, ErrorCodeRangeNotSatisfiable)
	var paths []string
	for fe, err := range c.Agent(a.ID).Files.List(ctx, FileListOptions{Recursive: true}) {
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, fe.Path)
	}
	if strings.Join(paths, ",") != "/home/user/workspace/notes,/home/user/workspace/notes/a.txt" {
		t.Errorf("list %v", paths)
	}

	res, err := c.Agent(a.ID).Exec.Run(ctx, ExecRequest{Command: []string{"cat", "notes/a.txt"}})
	if err != nil || res.ExitCode == nil || *res.ExitCode != 0 || res.Stdout != "hello, world" {
		t.Fatalf("exec %+v %v", res, err)
	}
	var out strings.Builder
	var exit *ExecExit
	for f, err := range c.Agent(a.ID).Exec.Stream(ctx, ExecRequest{Command: []string{"bash", "-c", "echo out; echo err >&2; exit 3"}}) {
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString(string(f.Kind) + ":" + f.Data)
		exit = f.Exit
	}
	if exit == nil || *exit.ExitCode != 3 || !strings.Contains(out.String(), "stdout:out\n") || !strings.Contains(out.String(), "stderr:err\n") {
		t.Fatalf("streamed exec %q %+v", out.String(), exit)
	}

	pty, err := c.Agent(a.ID).Terminals.Open(ctx, "term-1", OpenTerminalRequest{Command: []string{"bash", "--norc", "-i"}})
	if err != nil || pty.ID != "term-1" || pty.State != TerminalStateRunning {
		t.Fatalf("open %+v %v", pty, err)
	}
	again, err := c.Agent(a.ID).Terminals.Open(ctx, "term-1", OpenTerminalRequest{Command: []string{"bash", "--norc", "-i"}})
	if err != nil || again.ID != "term-1" {
		t.Fatalf("open again %+v %v", again, err)
	}
	conn, err := c.Agent(a.ID).Terminals.Attach(ctx, "term-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Resize(ctx, 100, 30); err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, []byte("echo pty-$((40+2))\n")); err != nil {
		t.Fatal(err)
	}
	var screen strings.Builder
	for !strings.Contains(screen.String(), "pty-42") {
		f, err := conn.Next(ctx)
		if err != nil {
			t.Fatalf("pty output %q: %v", screen.String(), err)
		}
		if f.Kind == TerminalOutput {
			screen.Write(f.Data)
		}
	}
	conn.Close()
	terminals, err := c.Agent(a.ID).Terminals.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	listed := 0
	for _, p := range terminals {
		if p.ID == "term-1" {
			listed++
		}
	}
	if listed != 1 {
		t.Errorf("term-1 listed %d times", listed)
	}
	if err := c.Agent(a.ID).Terminals.Close(ctx, "term-1"); err != nil {
		t.Fatal(err)
	}
	_, err = c.Agent(a.ID).Terminals.Get(ctx, "term-1")
	wantCode(t, err, ErrorCodeNotFound)

	if err := c.Agent(a.ID).Files.Delete(ctx, "notes", false); err == nil {
		t.Fatal("deleted a directory that is not empty")
	}
	if err := c.Agent(a.ID).Files.Delete(ctx, "notes", true); err != nil {
		t.Fatal(err)
	}
	_, err = c.Agent(a.ID).Files.Read(ctx, "notes/a.txt", ReadOptions{})
	wantCode(t, err, ErrorCodeNotFound)

	for _, p := range []string{"", "a/", "a\x00b", "\xff", strings.Repeat("a", 4097)} {
		_, err := c.Agent(a.ID).Files.Read(ctx, p, ReadOptions{})
		wantField(t, err, "path")
	}
	for _, id := range []string{"bad id", "..", strings.Repeat("a", 65)} {
		wantField(t, c.Agent(a.ID).Terminals.Close(ctx, id), "terminalId")
		_, err := c.Agent(a.ID).Terminals.Attach(ctx, id)
		wantField(t, err, "terminalId")
	}

	sawResync, sawChange := false, false
	timeout := time.After(time.Minute)
	for !(sawResync && sawChange) {
		select {
		case ev, ok := <-changes:
			if !ok {
				t.Fatalf("the watch ended; resync %v change %v", sawResync, sawChange)
			}
			sawResync = sawResync || ev.Resync
			sawChange = sawChange || (ev.Change != nil && strings.HasPrefix(ev.Change.Path, "/home/user/workspace/notes"))
		case <-timeout:
			t.Fatalf("the watch saw resync %v change %v", sawResync, sawChange)
		}
	}
	stopWatch()
	for range changes {
	}
}

func TestIntegrationAttachments(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	a := bareAgent(t, c)
	shot := AttachmentInput{Name: "shot.png", MediaType: "image/png", Data: []byte("\x89PNG not really")}
	first := NewMessageID()
	created, err := c.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{Harness: Ptr("claude-code"), Message: &SessionMessage{MessageID: &first, Text: "", Attachments: []AttachmentInput{shot}}})
	if err != nil || !created.Created || created.MessageID == nil || *created.MessageID != first {
		t.Fatalf("a create with an attachment %+v %v", created, err)
	}
	s := created.Session
	if b, err := c.Session(s.ID).ReadAttachment(ctx, first, "shot.png", ReadOptions{}); err != nil || !bytes.Equal(b.Data, shot.Data) {
		t.Fatalf("read %+v %v", b, err)
	}

	log := AttachmentInput{Name: "build log.txt", MediaType: "text/plain", Data: []byte("line 1\nline 2\n")}
	seed := "app-msg-" + NewAgentID()
	id, err := MessageIDFrom(seed)
	if err != nil {
		t.Fatal(err)
	}
	send := SessionMessage{MessageID: &id, Text: "What failed?", Attachments: []AttachmentInput{log, shot}}
	r1, err := c.Session(s.ID).Send(ctx, send)
	if err != nil || r1.MessageID != id {
		t.Fatalf("send %+v %v", r1, err)
	}
	again, _ := MessageIDFrom(seed)
	send.MessageID = &again
	r2, err := c.Session(s.ID).Send(ctx, send)
	if err != nil || *r2 != *r1 {
		t.Fatalf("the same send again %+v %v", r2, err)
	}
	send.Attachments = []AttachmentInput{log}
	_, err = c.Session(s.ID).Send(ctx, send)
	wantConflict(t, err, "message_id_exists")
	if b, err := c.Session(s.ID).ReadAttachment(ctx, r1.MessageID, "build log.txt", ReadOptions{Range: ByteRange(7, 12)}); err != nil || string(b.Data) != "line 2" {
		t.Fatalf("ranged read %+v %v", b, err)
	}
	path := "/home/user/workspace/.paddock/attachments/" + r1.MessageID + "/build log.txt"
	if b, err := c.Agent(a.ID).Files.Read(ctx, path, ReadOptions{}); err != nil || !bytes.Equal(b.Data, log.Data) {
		t.Fatalf("the file at %s: %+v %v", path, b, err)
	}

	base := "/home/user/workspace/.paddock/attachments/"
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	want := map[string][]wantAttachment{
		first:        {{shot, base + first + "/shot.png", DeliveryNative}},
		r1.MessageID: {{log, path, DeliveryPath}, {shot, base + r1.MessageID + "/shot.png", DeliveryNative}},
	}
	inputs := acceptedInputs(t, ctx, c, s.ID, first, r1.MessageID)
	for id, atts := range want {
		got, deliveries := inputs[id].Message.Attachments, inputs[id].Deliveries
		if len(got) != len(atts) || len(deliveries) != len(atts) {
			t.Fatalf("%s attachments %+v, delivered %v", id, got, deliveries)
		}
		for i, w := range atts {
			g := got[i]
			if g.Name != w.in.Name || g.Path != w.path || g.MediaType != w.in.MediaType || g.Size != int64(len(w.in.Data)) || g.Sha256 != sum(w.in.Data) || deliveries[i] != w.delivery {
				t.Errorf("%s attachment %d %+v delivery %v, want %+v", id, i, g, deliveries[i], w)
			}
		}
	}

	_, err = c.Session(s.ID).ReadAttachment(ctx, r1.MessageID, "other.png", ReadOptions{})
	wantCode(t, err, ErrorCodeNotFound)
	_, err = c.Session(s.ID).Send(ctx, SessionMessage{Text: "bad", Attachments: []AttachmentInput{{Name: "..", Data: []byte("x")}}})
	wantCode(t, err, ErrorCodeInvalidRequest)

	if _, err := c.Agent(a.ID).Files.Write(ctx, path, strings.NewReader("changed")); err != nil {
		t.Fatal(err)
	}
	_, err = c.Session(s.ID).ReadAttachment(ctx, r1.MessageID, "build log.txt", ReadOptions{})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != ErrorCodeConflict || apiErr.Reason != "attachment_changed" {
		t.Fatalf("a changed attachment: %v", err)
	}
}

type wantAttachment struct {
	in       AttachmentInput
	path     string
	delivery Delivery
}

func acceptedInputs(t *testing.T, ctx context.Context, c *Client, sessionID string, ids ...string) map[string]Item {
	t.Helper()
	for {
		page, err := c.Session(sessionID).HistoryPage(ctx, HistoryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]Item{}
		for _, turn := range page.Turns {
			for _, it := range turn.Items {
				if it.State == ItemStateAccepted {
					found[it.ID] = it
				}
			}
		}
		if !slices.ContainsFunc(ids, func(id string) bool { _, ok := found[id]; return !ok }) {
			return found
		}
		select {
		case <-ctx.Done():
			t.Fatalf("inputs %v not accepted: %+v", ids, page)
		case <-time.After(100 * time.Millisecond):
		}
	}
}
