// SPDX-License-Identifier: AGPL-3.0-only

package service_test

import (
	"context"
	"maps"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// ask has the agent ask a question whose time was over long ago.
func (e *env) ask(agent string) *corev1.Event {
	e.t.Helper()
	session := e.createSession(agent, &corev1.LayerConfig{AskUserTimeout: ptr(int64(60))})
	asked := time.Now().Add(-time.Hour)
	e.daemonEvent(agent, session, "trn_1", asked, &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
		SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}})
	return e.daemonEvent(agent, session, "trn_1", asked, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{
		SessionQuestionAsked: &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{{Id: "q1", Prompt: "Which?",
			Options: []*corev1.QuestionOption{{Id: "a", Label: "A"}}}}}}})
}

func (e *env) timedOut(agent string, q *corev1.Event) {
	e.t.Helper()
	answered := e.waitEvents(agent, 1, "session.question.answered")
	if d := data(e.t, answered[0]); d["by"] != "timeout" || *answered[0].Cause != q.Id {
		e.t.Fatalf("answered %v", d)
	}
}

func TestQuestionTimeoutThroughRiver(t *testing.T) {
	e := newEnv(t, true)
	agent := e.createAgent()
	e.timedOut(agent, e.ask(agent))
}

func TestAJobOfADeadGatewayIsWorkedAgain(t *testing.T) {
	e := newEnv(t, false)
	agent := e.createAgent()
	q := e.ask(agent)
	taken, err := e.db.Pool.Exec(e.ctx, `UPDATE river_job SET state = 'running', attempt = 1, attempted_at = now() - interval '2 minutes' WHERE kind = 'question_timeout'`)
	if err != nil || taken.RowsAffected() != 1 {
		t.Fatalf("the instance that dies takes %d jobs, %v", taken.RowsAffected(), err)
	}
	if err := e.gw.Start(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.timedOut(agent, q)
}

func TestReceiptsAreSwept(t *testing.T) {
	e := newEnv(t, false)
	old, fresh := time.Now().Add(-25*time.Hour), time.Now()
	for i, at := range []time.Time{old, fresh} {
		if _, err := e.db.Pool.Exec(e.ctx, `INSERT INTO gw_receipts (scope, idem_key, fingerprint, seed, status, body, created_at) VALUES ('prj_1/agt_1', $1, 'f', 's', 200, '', $2)`,
			[]string{"old", "fresh"}[i], at); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.gw.Start(e.ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the sweep", func() bool {
		var keys []string
		rows, err := e.db.Pool.Query(e.ctx, `SELECT idem_key FROM gw_receipts`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var k string
			rows.Scan(&k)
			keys = append(keys, k)
		}
		return len(keys) == 1 && keys[0] == "fresh"
	})
}

func TestLinkRefusesABadCredential(t *testing.T) {
	e := newEnv(t, false)
	agent := e.createAgent()
	other := e.createAgent()
	client := linkv1.NewDaemonGatewayClient(e.conn)
	hello := func(ctx context.Context) (*linkv1.GatewayFrame, error) {
		ctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		stream, err := client.Connect(ctx)
		if err != nil {
			return nil, err
		}
		if err := stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: &linkv1.Hello{AgentId: agent, DaemonVersion: "0.1.0",
			ProtocolVersion: link.ProtocolVersion, InstanceId: ids.New("dmn"), Start: linkv1.Start_START_FIRST_BOOT}}}); err != nil {
			return nil, err
		}
		return stream.Recv()
	}
	sign := func(agentID string) string {
		tok, err := e.credKey.Issue(signedtoken.AudienceGateway, agentID, "prj_1", time.Now(), time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	foreignKey, _ := signedtoken.NewKey()
	foreign, _ := signedtoken.ParseKeys(foreignKey)
	forged, _ := foreign.Issue(signedtoken.AudienceGateway, agent, "prj_1", time.Now(), time.Now().Add(time.Hour))
	expired, _ := e.credKey.Issue(signedtoken.AudienceGateway, agent, "prj_1", time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour))
	modelsAud, _ := e.credKey.Issue(signedtoken.AudienceModels, agent, "prj_1", time.Now(), time.Now().Add(time.Hour))
	noExpiry, _ := e.credKey.Sign(signedtoken.Claims{Audience: signedtoken.AudienceGateway, Subject: agent, Project: "prj_1", IssuedAt: time.Now().Unix()})
	agentToken, _ := foreign.Sign(signedtoken.Claims{Audience: signedtoken.AudienceAPI, Subject: agent, Project: "prj_1", IssuedAt: time.Now().Unix(),
		ExpiresAt: time.Now().Add(time.Hour).Unix(), TokenID: "tok_1", Author: signedtoken.Author{ID: "usr_1"}})
	apiAud, _ := e.credKey.Sign(signedtoken.Claims{Audience: signedtoken.AudienceAPI, Subject: agent, Project: "prj_1", IssuedAt: time.Now().Unix(),
		ExpiresAt: time.Now().Add(time.Hour).Unix(), TokenID: "tok_1", Author: signedtoken.Author{ID: "usr_1"}})
	for name, c := range map[string]struct {
		ctx  context.Context
		code codes.Code
	}{
		"none":        {e.ctx, codes.Unauthenticated},
		"forged":      {signedtoken.WithBearer(e.ctx, forged), codes.Unauthenticated},
		"garbage":     {signedtoken.WithBearer(e.ctx, "not-a-credential"), codes.Unauthenticated},
		"expired":     {signedtoken.WithBearer(e.ctx, expired), codes.Unauthenticated},
		"models aud":  {signedtoken.WithBearer(e.ctx, modelsAud), codes.Unauthenticated},
		"no exp":      {signedtoken.WithBearer(e.ctx, noExpiry), codes.Unauthenticated},
		"agent token": {signedtoken.WithBearer(e.ctx, agentToken), codes.Unauthenticated},
		"api aud":     {signedtoken.WithBearer(e.ctx, apiAud), codes.Unauthenticated},
		"other's":     {signedtoken.WithBearer(e.ctx, sign(other)), codes.PermissionDenied},
	} {
		if _, err := hello(c.ctx); status.Code(err) != c.code {
			t.Errorf("%s credential: %v, want %v", name, err, c.code)
		}
	}
	f, err := hello(signedtoken.WithBearer(e.ctx, sign(agent)))
	if err != nil || f.GetWelcome() == nil {
		t.Fatalf("the agent's credential: %v %v", f, err)
	}
	if eps := f.GetWelcome().GetModelEndpoints(); eps["claude-code"].GetBaseUrl() != "https://models.example.com" || eps["codex"].GetBaseUrl() != "https://models.example.com" {
		t.Fatalf("model endpoints %v", eps)
	}
	e.runtime.baseURL.Store("https://models2.example.com")
	e.runtime.resumes.Store(4)
	f, err = hello(signedtoken.WithBearer(e.ctx, sign(agent)))
	if err != nil || f.GetWelcome() == nil {
		t.Fatalf("the agent's credential again: %v %v", f, err)
	}
	if eps := f.GetWelcome().GetModelEndpoints(); eps["claude-code"].GetBaseUrl() != "https://models2.example.com" || eps["codex"].GetBaseUrl() != "https://models2.example.com" {
		t.Fatalf("model endpoints after the runtime's base URL changed %v", eps)
	}
	if got := f.GetWelcome().GetSandboxResumes(); got != 4 {
		t.Fatalf("sandbox resumes %d, want the runtime's 4", got)
	}
}

func TestAConnectedDaemonIsToldWhatTheApiCounted(t *testing.T) {
	e := newEnv(t, false)
	agent := e.createAgent()
	token, err := e.credKey.Issue(signedtoken.AudienceGateway, agent, "prj_1", time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(signedtoken.WithBearer(e.ctx, token), wait)
	defer cancel()
	stream, err := linkv1.NewDaemonGatewayClient(e.conn).Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: &linkv1.Hello{AgentId: agent, DaemonVersion: "0.1.0",
		ProtocolVersion: link.ProtocolVersion, InstanceId: ids.New("dmn"), Start: linkv1.Start_START_FIRST_BOOT}}}); err != nil {
		t.Fatal(err)
	}
	for {
		f, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if u := f.GetAgentUsage(); u != nil {
			if u.GetToday().GetOutputTokens() != 7 || u.GetMonth().GetOutputTokens() != 70 {
				t.Fatalf("the daemon was told %v", u)
			}
			return
		}
	}
}

func TestQuietAgentSleepsThroughTheLifecycleLoop(t *testing.T) {
	e := newEnv(t, true, func(c *service.Config) {
		c.Timings.Sweep = 100 * time.Millisecond
	})
	agent := e.createAgent()
	if _, err := svcv1.NewSandboxesClient(e.conn).SetInstanceIdleSleep(e.ctx, &svcv1.SetInstanceIdleSleepRequest{AgentId: agent, IdleSleepSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	e.runtime.awake.Store(&agent)
	tok, err := e.credKey.Issue(signedtoken.AudienceGateway, agent, "prj_1", time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(signedtoken.WithBearer(e.ctx, tok))
	defer cancel()
	stream, err := linkv1.NewDaemonGatewayClient(e.conn).Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: &linkv1.Hello{AgentId: agent, DaemonVersion: "0.1.0",
		ProtocolVersion: link.ProtocolVersion, InstanceId: ids.New("dmn"), Start: linkv1.Start_START_FIRST_BOOT}}}); err != nil {
		t.Fatal(err)
	}
	if f, err := stream.Recv(); err != nil || f.GetWelcome() == nil {
		t.Fatalf("hello: %v %v", f, err)
	}
	go func() {
		for {
			f, err := stream.Recv()
			if err != nil {
				return
			}
			if r := f.GetRequest(); r != nil && r.GetQuery() == linkv1.Query_QUERY_WORK {
				stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Reply{Reply: &linkv1.Reply{RequestId: r.GetRequestId(),
					Outcome: &linkv1.Reply_Result{Result: &linkv1.QueryResult{Result: &linkv1.QueryResult_Work{Work: &linkv1.Work{}}}}}}})
			}
		}
	}()
	waitFor(t, "the runtime's sleep", func() bool { return e.runtime.sleeps.Load() > 0 })
}

func TestLiveFramesSwept(t *testing.T) {
	e := newEnv(t, false, func(c *service.Config) { c.Timings.LiveSweep = 100 * time.Millisecond })
	for i, at := range []time.Time{time.Now().Add(-time.Hour), time.Now().Add(time.Hour)} {
		if _, err := e.db.Pool.Exec(e.ctx, `INSERT INTO gw_live (agent_id, key, pos, published_at, type, event)
VALUES ('agt_1', $1, nextval('gw_live_pos'), $2, 'session.message.delta', '')`, []string{"old", "fresh"}[i], at); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.gw.Start(e.ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the live sweep", func() bool {
		var keys []string
		rows, err := e.db.Pool.Query(e.ctx, `SELECT key FROM gw_live`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var k string
			rows.Scan(&k)
			keys = append(keys, k)
		}
		return len(keys) == 1 && keys[0] == "fresh"
	})
}

func TestRuntimePurgesADeletedAgent(t *testing.T) {
	e := newEnv(t, false)
	agent := e.createAgent()
	sandboxes := svcv1.NewSandboxesClient(e.conn)
	if _, err := sandboxes.PurgeAgent(e.ctx, &svcv1.PurgeAgentRequest{AgentId: agent}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("the purge of a live agent: %v", err)
	}
	if _, err := svcv1.NewGatewayClient(e.conn).DeleteAgent(e.ctx, &svcv1.DeleteAgentRequest{AgentId: agent, EventId: ids.New("evt"),
		Requester: &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}}); err != nil {
		t.Fatal(err)
	}
	e.db.Fill(t, agent)
	for range 2 {
		if _, err := sandboxes.PurgeAgent(e.ctx, &svcv1.PurgeAgentRequest{AgentId: agent}); err != nil {
			t.Fatalf("the purge of a deleted agent: %v", err)
		}
	}
	if left := e.db.Rows(t, agent); !maps.Equal(left, map[string]int{"gw_agents": 1, "gw_fork_ended": 1}) {
		t.Fatalf("the purge leaves %v: gw_agents says that the id is used up, gw_fork_ended goes by its age", left)
	}
	if _, err := sandboxes.PurgeAgent(e.ctx, &svcv1.PurgeAgentRequest{AgentId: ids.New("agt")}); status.Code(err) != codes.NotFound {
		t.Fatalf("the purge of an unknown agent: %v", err)
	}
}
