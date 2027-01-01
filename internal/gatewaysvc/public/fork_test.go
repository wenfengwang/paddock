// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	gwlifecycle "github.com/wenfengwang/paddock/internal/gatewaysvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func forking(err error) bool {
	e, ok := apierror.Of(err)
	return ok && e.Status == 503 && e.Reason == "forking"
}

func TestWritesToAPendingForkAreRefused(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	asking := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	e.startTurn(asking, "trn_1")
	question := e.ask(asking, "trn_1")
	life := gwlifecycle.New(gwlifecycle.Options{Store: e.store, Pool: e.db.Pool, Forked: e.dirs.Forked})
	target, op := ids.New("agt"), "op_1"
	if err := life.BeginFork(e.ctx, e.agent, target, op, testProject); err != nil {
		t.Fatal(err)
	}
	e.api.mu.Lock()
	e.api.agents[target] = true
	e.api.mu.Unlock()

	r := e.do("POST", "/v1/agents/"+target+"/sessions", `{}`)
	e.want(r, 503, "unavailable(forking)")
	if retryable, _ := r.body["error"].(map[string]any)["retryable"].(bool); !retryable {
		t.Fatalf("the refusal is not retryable: %s", r.raw)
	}
	e.want(e.do("GET", "/v1/agents/"+target+"/sessions", ""), 200, "")
	update := func(r *svcv1.UpdateAgentRequest) func() error {
		r.AgentId, r.EventId, r.Requester = target, evt(), &svcv1.Requester{Actor: user.Actor}
		return func() error { return e.ctl.UpdateAgent(e.ctx, r) }
	}
	writes := map[string]func() error{
		"metadata": update(&svcv1.UpdateAgentRequest{Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{"team": structpb.NewStringValue("b")}}}),
		"config": func() error {
			_, err := e.dirs.UpdateAgentConfig(e.ctx, change(t, target, `{"model":"claude-opus-5-5"}`))
			return err
		},
		"self-edit":  update(&svcv1.UpdateAgentRequest{SelfEdit: ptr(false)}),
		"idle sleep": update(&svcv1.UpdateAgentRequest{IdleSleep: &svcv1.OwnIdleSleep{Seconds: ptr(int32(60))}}),
		"session": func() error {
			_, err := e.ctl.CreateSession(e.ctx, control.CreateSession{AgentID: target, SessionID: ids.New("ses"), EventID: evt(), Harness: "claude-code", Requester: user})
			return err
		},
	}
	for name, write := range writes {
		if err := write(); !forking(err) {
			t.Errorf("%s on a pending fork: %v", name, err)
		}
	}

	asked, tables := ids.New("ses"), []string{"gw_sessions", "gw_view_objects"}
	for _, table := range tables {
		if _, err := e.db.Pool.Exec(e.ctx, `INSERT INTO `+table+` SELECT (jsonb_populate_record(NULL::`+table+`,
  to_jsonb(s) || jsonb_build_object('session_id', $1::text, 'agent_id', $2::text))).* FROM `+table+` s WHERE s.session_id = $3`, asked, target, asking); err != nil {
			t.Fatal(err)
		}
	}
	e.want(e.do("POST", "/v1/sessions/"+asked+"/questions/"+question+"/answer", `{"dismiss":true}`), 503, "unavailable(forking)")
	if _, err := e.ctl.AnswerQuestion(e.ctx, control.AnswerQuestion{AgentID: target, SessionID: asked, QuestionID: question, EventID: evt(), MessageID: ids.New("msg"),
		Dismiss: true, Requester: user}); !forking(err) {
		t.Errorf("an answer on a pending fork: %v", err)
	}
	for _, table := range tables {
		if _, err := e.db.Pool.Exec(e.ctx, `DELETE FROM `+table+` WHERE session_id = $1`, asked); err != nil {
			t.Fatal(err)
		}
	}

	stop := &svcv1.SandboxEvent{EventId: evt(), Type: "agent.sandbox.rebooted", OccurredAt: corejson.FormatTime(e.clock.Now()),
		Data: &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "cold_boot"}}}}
	if _, err := life.AppendSandboxEvent(e.ctx, e.agent, stop); err != nil {
		t.Fatal(err)
	}
	sessions, err := life.CopyLog(e.ctx, e.agent, target, op, stop.GetEventId())
	if err != nil {
		t.Fatal(err)
	}
	e.want(e.do("POST", "/v1/agents/"+target+"/sessions", `{}`), 200, "")
	r = e.do("GET", "/v1/sessions/"+sessions[asking], "")
	e.want(r, 200, "")
	if r.body["summary"].(map[string]any)["lastTurn"] == nil {
		t.Fatalf("the copy has no stored summary: %s", r.raw)
	}
	e.want(e.do("POST", "/v1/sessions/"+sessions[s]+"/messages", `{"message":{"text":"hi"}}`), 200, "")
	for name, write := range writes {
		if err := write(); err != nil {
			t.Errorf("%s after the copy: %v", name, err)
		}
	}
}
