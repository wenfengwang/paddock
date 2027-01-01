// SPDX-License-Identifier: AGPL-3.0-only

package inbox_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func text(id, s string) *corev1.Message {
	return &corev1.Message{Id: id, Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: s}}}
}

func stop(c *corev1.StopContent) *corev1.Message {
	return &corev1.Message{Kind: "user.stop", Content: &corev1.Message_Stop{Stop: c}}
}

func to(session string) inbox.Target { return inbox.Target{SessionID: session} }

func named(externalID string) inbox.Target { return inbox.Target{ExternalID: &externalID} }

func (e *env) send(target inbox.Target, m *corev1.Message) (*inbox.SendResult, error) {
	return e.svc.Send(e.ctx, inbox.Send{AgentID: e.agent, Target: target, Message: m, Actor: user.Actor})
}

func TestSendIsOneAppend(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	target := named("chat")
	target.Create = inbox.Create{Harness: ptr("codex"), Cwd: ptr("app"), SystemPrompt: ptr("Be brief."), Config: &corev1.LayerConfig{Model: ptr("gpt-5.5")},
		Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{"title": structpb.NewStringValue("Login")}}}
	before := e.head()
	res, err := e.send(target, text("", "Fix the login bug"))
	if err != nil {
		t.Fatal(err)
	}
	evs := e.since(before)
	if fmt.Sprint(types(evs)) != "[session.lifecycle.created message.queued]" {
		t.Fatalf("log %v", types(evs))
	}
	created, queued := evs[0], evs[1]
	if created.RecordedAt != queued.RecordedAt {
		t.Fatal("the send's events were not appended together")
	}
	if created.Cause != nil || queued.Cause == nil || *queued.Cause != created.Id {
		t.Fatalf("causes %v and %v, want none and %s", created.Cause, queued.Cause, created.Id)
	}
	if created.GetActor().GetId() != "usr_1" || queued.GetActor().GetId() != "usr_1" {
		t.Fatalf("actors %s and %s", created.Actor, queued.Actor)
	}
	if c := created.GetData().GetSessionLifecycleCreated(); c.GetExternalId() != "chat" || c.GetCwd() != "app" || c.GetHarness() != "codex" ||
		c.GetConfig().GetModel() != "gpt-5.5" || c.GetMetadata().AsMap()["title"] != "Login" {
		t.Fatalf("created %s", created.Data)
	}
	if res.SessionID != *created.SessionId || res.SessionID != *queued.SessionId || !res.Created || res.MessageID != queued.GetData().GetMessageQueued().GetMessage().GetId() {
		t.Fatalf("send result %+v", res)
	}
	if got := e.row(`SELECT system_prompt FROM gw_sessions WHERE session_id = $1`, res.SessionID); got != "Be brief." {
		t.Fatalf("system prompt %q", got)
	}
	if fmt.Sprint(e.life.woken) != "[message "+queued.Id+"]" {
		t.Fatalf("woken for %v", e.life.woken)
	}

	for _, existing := range []inbox.Target{target, to(res.SessionID)} {
		before := e.head()
		got, err := e.send(existing, stop(&corev1.StopContent{}))
		if err != nil || got.SessionID != res.SessionID || got.Created {
			t.Fatalf("send to %+v = %+v, %v", existing, got, err)
		}
		if evs := e.since(before); len(evs) != 1 || evs[0].Type != "message.queued" || evs[0].Cause != nil {
			t.Fatalf("log %v", types(evs))
		}
	}
	if n := e.queued(res.SessionID); n != 3 {
		t.Fatalf("%d queued messages", n)
	}
}

func TestRefusedSends(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	other := &inbox.Send{AgentID: ids.New("agt"), Target: named("chat"), Message: text("", "hi"), Actor: user.Actor}
	head := e.head()
	if _, err := e.send(to(ids.New("ses")), text("", "hi")); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("a send to a missing session = %v, want not found", err)
	}
	if _, err := e.svc.Send(e.ctx, *other); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("a send to a missing agent = %v, want not found", err)
	}
	for name, c := range map[string]struct {
		create  inbox.Create
		message *corev1.Message
		field   string
	}{
		"harness":  {inbox.Create{Harness: ptr("emacs")}, text("", "hi"), "harness"},
		"model":    {inbox.Create{Config: &corev1.LayerConfig{Model: ptr("")}}, text("", "hi"), "config.model"},
		"metadata": {inbox.Create{Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{strings.Repeat("k", 129): structpb.NewBoolValue(true)}}}, text("", "hi"), "metadata"},
		"id":       {inbox.Create{}, text("msg_nope", "hi"), "messageId"},
		"empty":    {inbox.Create{}, text("", ""), "message.text"},
		"long":     {inbox.Create{}, text("", strings.Repeat("a", 100_001)), "message.text"},
		"task":     {inbox.Create{}, stop(&corev1.StopContent{TaskId: ptr("")}), "target.taskId"},
		"thread":   {inbox.Create{}, stop(&corev1.StopContent{ThreadId: ptr(strings.Repeat("t", 256))}), "target.threadId"},
		"kind":     {inbox.Create{}, &corev1.Message{Kind: "assistant.text", Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: "x"}}}, "message"},
	} {
		_, err := e.send(inbox.Target{Create: c.create}, c.message)
		var field string
		if own, ok := apierror.Of(err); ok {
			field = own.Details.GetField()
		}
		if field != c.field {
			t.Errorf("%s: %v, want %s refused", name, err, c.field)
		}
	}
	if e.head() != head {
		t.Fatal("a refused send was recorded")
	}
}

func TestSendToExistingSessionPoolAcquisitions(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	session := e.createSession(nil)
	before := e.db.Pool.Stat().AcquireCount()
	res, err := e.send(to(session), text(ids.New("msg"), "hello"))
	if err != nil || res.SessionID != session || res.Created {
		t.Fatalf("send to an existing session = %+v, %v", res, err)
	}
	if n := e.db.Pool.Stat().AcquireCount() - before; n > 4 {
		t.Fatalf("send acquired %d connections, want at most four (message, agent, session, append)", n)
	}
}

func TestSendRetriedByMessageID(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	id := ids.New("msg")
	first, err := e.send(named("thread_7f3"), text(id, "Fix the login bug"))
	if err != nil || first.MessageID != id || !first.Created {
		t.Fatalf("first %+v, %v", first, err)
	}
	head := e.head()
	for name, target := range map[string]inbox.Target{"the external id": named("thread_7f3"), "the session id": to(first.SessionID)} {
		again, err := e.send(target, text(id, "Fix the login bug"))
		if err != nil || again.SessionID != first.SessionID || again.MessageID != id || again.Created {
			t.Fatalf("a retry by %s = %+v, %v", name, again, err)
		}
	}
	if _, err := e.ctl.DeleteSession(e.ctx, e.agent, first.SessionID, evt(), user); err != nil {
		t.Fatal(err)
	}
	if e.head() != head+1 {
		t.Fatal("a retry was recorded")
	}
	head++
	if gone, err := e.send(to(first.SessionID), text(id, "Fix the login bug")); err != nil || gone.SessionID != first.SessionID {
		t.Fatalf("a retry by the id of a session deleted since = %+v, %v", gone, err)
	}
	for name, s := range map[string]inbox.Send{
		"text":    {Target: to(first.SessionID), Message: text(id, "Fix the logout bug"), Actor: user.Actor},
		"session": {Target: named("other"), Message: text(id, "Fix the login bug"), Actor: user.Actor},
		"actor":   {Target: to(first.SessionID), Message: text(id, "Fix the login bug"), Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_2")}},
		"new":     {Target: named("thread_7f3"), Message: text(id, "Fix the login bug"), Actor: user.Actor},
	} {
		s.AgentID = e.agent
		if _, err := e.svc.Send(e.ctx, s); !errors.Is(err, control.ErrMessageIDExists) {
			t.Fatalf("%s: %v, want message id exists", name, err)
		}
	}
	if e.head() != head {
		t.Fatal("a conflicting send was recorded")
	}

	fresh := ids.New("msg")
	created, err := e.send(inbox.Target{}, text(fresh, "hi"))
	if err != nil {
		t.Fatal(err)
	}
	if again, err := e.send(inbox.Target{}, text(fresh, "hi")); err != nil || again.SessionID != created.SessionID {
		t.Fatalf("a send to a new session retried = %+v, %v", again, err)
	}
	second := ids.New("msg")
	if _, err := e.send(to(created.SessionID), text(second, "more")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.send(inbox.Target{}, text(second, "more")); !errors.Is(err, control.ErrMessageIDExists) {
		t.Fatalf("a new session with the id of a later message = %v, want message id exists", err)
	}
}

func TestSendsAtOnceCreateOneSession(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	const n = 8
	results := make([]*inbox.SendResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = e.send(named("chat"), text("", fmt.Sprintf("message %d", i)))
		}()
	}
	wg.Wait()
	created := 0
	for i, r := range results {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if r.SessionID != results[0].SessionID {
			t.Fatalf("sessions %s and %s of one external id", results[0].SessionID, r.SessionID)
		}
		if r.Created {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("%d sends say they created the session", created)
	}
	if got := e.queued(results[0].SessionID); got != n {
		t.Fatalf("%d queued messages, want %d", got, n)
	}
}

func TestSendToADeletedAgent(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	session := e.createSession(nil)
	if _, err := e.ctl.DeleteAgent(e.ctx, e.agent, evt(), user); err != nil {
		t.Fatal(err)
	}
	for _, target := range []inbox.Target{to(session), named("chat"), {}} {
		if _, err := e.send(target, text("", "hi")); !errors.Is(err, control.ErrNotFound) {
			t.Fatalf("a send to %+v of a deleted agent = %v, want not found", target, err)
		}
	}
	if err := e.ctl.PurgeAgent(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	if _, err := e.send(named("chat"), text("", "hi")); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("a send to a purged agent = %v, want not found", err)
	}
	if _, err := e.store.Log(e.agent).Head(e.ctx); !errors.Is(err, eventstore.ErrDeleted) {
		t.Fatal(err)
	}
}

func TestSendHarness(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	harness := func(r *inbox.SendResult, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return e.row(`SELECT harness FROM gw_sessions WHERE session_id = $1`, r.SessionID)
	}
	if h := harness(e.send(inbox.Target{}, text("", "hi"))); h != "claude-code" {
		t.Fatalf("a session without a harness runs %q, want the agent's default", h)
	}

	e.agent = ids.New("agt")
	if _, err := e.ctl.CreateAgent(e.ctx, control.CreateAgent{AgentID: e.agent, EventID: evt(), Requester: user,
		Commit: directorytest.Create(&linkv1.Definition{})}); err != nil {
		t.Fatal(err)
	}
	var invalid *apierror.Error
	if _, err := e.send(inbox.Target{}, text("", "hi")); !errors.As(err, &invalid) || invalid.Details.GetField() != "harness" {
		t.Fatalf("a bare agent's session without a harness = %v, want harness refused", err)
	}
	if h := harness(e.send(inbox.Target{Create: inbox.Create{Harness: ptr("codex")}}, text("", "hi"))); h != "codex" {
		t.Fatalf("a bare agent's session runs %q, want codex", h)
	}
}
