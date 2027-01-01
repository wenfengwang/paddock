// SPDX-License-Identifier: AGPL-3.0-only

package link_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func askedData() *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{SessionQuestionAsked: &corev1.SessionQuestionAskedData{
		Questions: []*corev1.Question{{Id: "q1", Prompt: "Which?", Options: []*corev1.QuestionOption{{Id: "a", Label: "A"}}}},
	}}}
}

func (e *env) answer(s, thread, turn, question string) *corev1.Event {
	e.t.Helper()
	ev := e.apiEvent("session.question.answered", &s, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAnswered{SessionQuestionAnswered: &corev1.SessionQuestionAnsweredData{
		QuestionId: question, By: "user", Answers: map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{"a"}}},
	}}})
	ev.ThreadId, ev.TurnId = &thread, &turn
	e.apiAppend(ev)
	return ev
}

func TestQuestionAndAnswerFrames(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	q, m := e.queueUser(s, "pick one")
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	turn := d.openTurn(s, q, m)
	ask := dev("session.question.asked", askedData(), inSession(s), onTurn("main", turn))
	d.appended(ask)

	ans := e.answer(s, "main", turn, ask.Id)
	st := d.next(changed).GetSessionChanged().GetSession()
	if a := st.GetAnswers(); st.GetSessionId() != s || len(a) != 1 || a[0].GetSessionId() != s || a[0].GetQuestionId() != ask.Id || a[0].GetEventId() != ans.Id ||
		a[0].GetAnswers()["q1"].GetOptionIds()[0] != "a" {
		t.Fatalf("the frame of the answer %v", st)
	}
	d.close()

	_, w := e.connect("gw1", hello(e.agent, "inst-2", linkv1.Start_START_REBOOT))
	if a := w.GetSessions()[0].GetAnswers(); len(a) != 1 || a[0].GetQuestionId() != ask.Id || a[0].GetEventId() != ans.Id {
		t.Fatalf("Welcome answers %v, want the answered question of the open turn", a)
	}
}

func TestWelcomeSandbox(t *testing.T) {
	e := newEnv(t)
	eps := map[string]*linkv1.ModelEndpoint{
		"claude-code": {BaseUrl: "https://models.example.com"},
		"pi":          {BaseUrl: "https://models.example.com", ProviderProtocols: map[string]string{"own": "openai"}},
	}
	e.gatewayWith("gw1", func(o *link.Options) {
		o.Sandbox = func(context.Context, string) (link.Sandbox, error) {
			return link.Sandbox{ModelEndpoints: eps, Resumes: 3}, nil
		}
	})
	_, w := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	if got := w.GetModelEndpoints(); len(got) != 2 || got["claude-code"].GetBaseUrl() != "https://models.example.com" ||
		got["pi"].GetProviderProtocols()["own"] != "openai" || w.GetSandboxResumes() != 3 {
		t.Fatalf("Welcome model endpoints %v, sandbox resumes %d", got, w.GetSandboxResumes())
	}
}

func routeNamesOnWire(t *testing.T, ep *linkv1.ModelEndpoint) []string {
	t.Helper()
	data, err := proto.Marshal(ep)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for len(data) > 0 {
		number, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			t.Fatal("invalid endpoint tag")
		}
		data = data[n:]
		if number == 4 && typ == protowire.BytesType {
			name, size := protowire.ConsumeString(data)
			if size < 0 {
				t.Fatal("invalid route name")
			}
			names = append(names, name)
		}
		size := protowire.ConsumeFieldValue(number, typ, data)
		if size < 0 {
			t.Fatal("invalid endpoint field")
		}
		data = data[size:]
	}
	return names
}

func TestModelEndpointsRefresh(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	models := []string{"own/m1"}
	var unavailable bool
	failed := 0
	const base = "https://models.example.com"
	endpoints := func(url string) map[string]*linkv1.ModelEndpoint {
		return map[string]*linkv1.ModelEndpoint{
			"claude-code": {BaseUrl: url, ProviderModels: slices.Clone(models)},
			"native":      {BaseUrl: url, ProviderModels: slices.Clone(models)},
		}
	}
	e.gatewayWith("gw1", func(o *link.Options) {
		o.HeartbeatInterval = 10 * time.Millisecond
		o.Sandbox = func(context.Context, string) (link.Sandbox, error) {
			mu.Lock()
			defer mu.Unlock()
			return link.Sandbox{ModelEndpoints: endpoints(base), ModelBaseURL: base}, nil
		}
		o.ModelEndpoints = func(context.Context, string) (map[string]*linkv1.ModelEndpoint, error) {
			mu.Lock()
			defer mu.Unlock()
			if unavailable {
				failed++
				return nil, context.DeadlineExceeded
			}
			return endpoints(""), nil
		}
	})
	check := func(eps map[string]*linkv1.ModelEndpoint, want []string) {
		t.Helper()
		for _, name := range []string{"claude-code", "native"} {
			ep := eps[name]
			if ep.GetBaseUrl() != base || !slices.Equal(routeNamesOnWire(t, ep), want) {
				t.Fatalf("%s endpoint %v, want routes %v", name, ep, want)
			}
		}
	}
	d, w := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	check(w.GetModelEndpoints(), []string{"own/m1"})
	mu.Lock()
	unavailable = true
	mu.Unlock()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return failed > 2 })
	mu.Lock()
	unavailable, models = false, nil
	mu.Unlock()
	f := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetModelEndpoints() != nil }).GetModelEndpoints()
	check(f.GetEndpoints(), nil)
}

// A message does not wait for an api that does not answer. The daemon has the last endpoints, and gets no others.
func TestAMessageDoesNotWaitForTheEndpoints(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := e.createSession()
	last := map[string]*linkv1.ModelEndpoint{"codex": {ProviderModels: []string{"old"}}}
	e.gatewayWith("gw1", func(o *link.Options) {
		o.HeartbeatInterval = time.Minute
		o.Sandbox = func(context.Context, string) (link.Sandbox, error) { return link.Sandbox{ModelEndpoints: last}, nil }
		o.ModelEndpoints = func(ctx context.Context, _ string) (map[string]*linkv1.ModelEndpoint, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
	})
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	_, m := e.queueUser(s, "hello")
	f := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetModelEndpoints() != nil || changed(f) })
	if q := f.GetSessionChanged().GetSession().GetQueued(); len(q) != 1 || q[0].GetMessage().GetId() != m {
		t.Fatalf("got %v, want the message %s", f, m)
	}
}

func TestRefreshBeforeSessionOpenedWithInput(t *testing.T) {
	e := newEnv(t)
	e.gatewayWith("gw1", func(o *link.Options) {
		o.HeartbeatInterval = time.Minute
		o.Sandbox = func(context.Context, string) (link.Sandbox, error) {
			return link.Sandbox{ModelBaseURL: "https://models.example.com", ModelEndpoints: map[string]*linkv1.ModelEndpoint{"codex": {BaseUrl: "https://models.example.com", ProviderModels: []string{"old"}}}}, nil
		}
		o.ModelEndpoints = func(context.Context, string) (map[string]*linkv1.ModelEndpoint, error) {
			return map[string]*linkv1.ModelEndpoint{"codex": {ProviderModels: []string{"new"}}}, nil
		}
	})
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	s := ids.New("ses")
	e.apiAppend(e.apiEvent("session.lifecycle.created", &s, &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{Harness: "codex", Config: &corev1.LayerConfig{}, Metadata: &structpb.Struct{}}}}),
		e.apiEvent("message.queued", &s, &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: userText("first")}}}))
	f := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetModelEndpoints() != nil || changed(f) })
	if got := f.GetModelEndpoints().GetEndpoints()["codex"].GetProviderModels(); !slices.Equal(got, []string{"new"}) {
		t.Fatalf("received %v before a complete snapshot", f)
	}
	st := d.next(changed).GetSessionChanged().GetSession()
	if st.GetSessionId() != s || len(st.GetQueued()) != 1 {
		t.Fatalf("missing queued input: %v", st)
	}
}

func TestRollbackEndsTurnsWaitingOnQuestions(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	q, m := e.queueUser(s, "pick one")
	d, _ := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	turn := d.openTurn(s, q, m)
	ask := dev("session.question.asked", askedData(), inSession(s), onTurn("main", turn))
	d.appended(ask)
	d.close()

	rb := e.apiEvent("agent.sandbox.rolled_back", nil, &corev1.EventData{Data: &corev1.EventData_AgentSandboxRolledBack{
		AgentSandboxRolledBack: &corev1.AgentSandboxRolledBackData{SnapshotAt: nowString()}}})
	rb.AgentId, rb.Actor = e.agent, &corev1.Actor{Kind: "system"}
	if _, err := projection.StageWake(e.ctx, e.db.Pool, rb); err != nil {
		t.Fatal(err)
	}
	before := e.head().Offset
	d, w := e.connect("gw1", hello(e.agent, "inst-1", linkv1.Start_START_FIRST_BOOT))
	if evs := e.events(before); len(evs) != 1 || evs[0].Id != rb.Id {
		t.Fatalf("Hello appended %v", types(evs))
	}
	st := w.GetSessions()[0]
	if st.GetMainTurn().GetTurnId() != turn || st.GetMainTurn().GetEnd() != nil || st.GetSandboxChange().GetEventId() != rb.Id {
		t.Fatalf("Welcome %v", st)
	}
	d.appended(dev("session.turn.ended", turnEnded("interrupted", ptr("cold_boot")), inSession(s), onTurn("main", turn), byActor("system"), caused(rb.Id)))
	if q, err := projection.PendingQuestion(e.ctx, e.db.Pool, s, ask.Id); err != nil || q != nil {
		t.Fatalf("pending %v, %v after the rollback", q, err)
	}
}
