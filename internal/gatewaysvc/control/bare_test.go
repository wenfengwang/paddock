// SPDX-License-Identifier: AGPL-3.0-only

package control_test

import (
	"encoding/json"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestBareAgent(t *testing.T) {
	e := newEnv(t)
	meta, _ := structpb.NewStruct(map[string]any{"owner": "ada"})
	bare := e.creation(&linkv1.Definition{})
	bare.Metadata = meta
	if _, err := e.svc.CreateAgent(e.ctx, bare); err != nil {
		t.Fatal(err)
	}
	if d := e.last().GetData().GetAgentLifecycleCreated(); d.TemplateVersion != nil || d.GetMetadata().GetFields()["owner"].GetStringValue() != "ada" {
		t.Fatalf("created data %v", d)
	}
	st := e.state()
	if st.TemplateName != "" || st.TemplateVersion != 0 || st.Metadata.GetFields()["owner"].GetStringValue() != "ada" {
		t.Fatalf("state %+v", st)
	}
	if _, err := e.svc.CreateSession(e.ctx, control.CreateSession{AgentID: e.agent, SessionID: ids.New("ses"), EventID: evt(), Requester: user}); !refused(err, 400) {
		t.Fatalf("a bare agent's session without a harness = %v, want invalid", err)
	}
	s := e.createSession(func(r *control.CreateSession) { r.Harness = "pi" })
	if st, err := projection.SessionState(e.ctx, e.db.Pool, s, 0); err != nil || st.GetHarness() != "pi" {
		t.Fatalf("session %v, %v", st, err)
	}
}

func TestAgentMetadata(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	set := func(m map[string]*structpb.Value) (added int, err error) {
		before := len(e.events(e.agent))
		err = e.svc.UpdateAgent(e.ctx, &svcv1.UpdateAgentRequest{AgentId: e.agent, EventId: evt(), Metadata: &structpb.Struct{Fields: m}, Requester: asUser})
		return len(e.events(e.agent)) - before, err
	}
	if n, err := set(map[string]*structpb.Value{"team": val(t, "infra"), "n": val(t, 1)}); err != nil || n != 1 {
		t.Fatalf("set = %d, %v", n, err)
	}
	if n, err := set(map[string]*structpb.Value{"team": nil, "n": val(t, 1)}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if c := e.last().GetData().GetAgentMetadataUpdated().GetChanges(); len(c) != 1 || c["team"].GetFrom().GetStringValue() != "infra" {
		t.Fatalf("changes %v", c)
	}
	if n, err := set(map[string]*structpb.Value{"n": val(t, 1)}); err != nil || n != 0 {
		t.Fatalf("a set that changes nothing = %d, %v", n, err)
	}
	if m := e.state().Metadata.GetFields(); len(m) != 1 || m["n"].GetNumberValue() != 1 {
		t.Fatalf("metadata %v", m)
	}
	for name, m := range map[string]map[string]*structpb.Value{
		"long key":  {strings.Repeat("k", control.MaxMetadataKey+1): val(t, 1)},
		"too large": {"blob": val(t, strings.Repeat("x", control.MaxMetadataBytes))},
		"nothing":   {},
	} {
		if _, err := set(m); !refused(err, 400) && !refused(err, 413) {
			t.Errorf("%s: set = %v, want invalid", name, err)
		}
	}
	big, _ := structpb.NewStruct(map[string]any{"blob": strings.Repeat("x", control.MaxMetadataBytes)})
	if _, err := e.svc.CreateAgent(e.ctx, control.CreateAgent{AgentID: ids.New("agt"), EventID: evt(), Metadata: big, Requester: user}); !refused(err, 413) {
		t.Fatalf("create with too much metadata = %v", err)
	}
}

func TestSessionConfigLayer(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	s := e.createSession()
	changes := map[string]json.RawMessage{
		"askUserTimeout":    json.RawMessage(`600`),
		"rules":             json.RawMessage(`{"allow":["Bash(ls)"],"deny":[]}`),
		"mcpServers.github": json.RawMessage(`{"name":"github","kind":"http","command":"","args":null,"env":null,"url":"https://mcp.example.com","headers":null,"enabled":true}`),
		"env":               json.RawMessage(`{"A":"1"}`),
	}
	if seq, err := e.svc.UpdateSessionConfig(e.ctx, e.agent, s, evt(), changes, user); err != nil || seq == 0 {
		t.Fatalf("update = %d, %v", seq, err)
	}
	cfg := e.settings(s)
	if c := e.last().GetData().GetSessionConfigUpdated(); c.GetFrom().AskUserTimeout != nil || !proto.Equal(c.GetTo(), cfg) {
		t.Fatalf("changes %v", c)
	}
	if cfg.GetAskUserTimeout() != 600 || len(cfg.GetMcpServers()) != 1 || cfg.GetRules().GetAllow()[0] != "Bash(ls)" || cfg.GetEnv()["A"] != "1" {
		t.Fatalf("session layer %v", cfg)
	}
	merged, err := projection.ReadSession(e.ctx, e.db.Pool, s)
	if err != nil || merged.Config.GetAskUserTimeout() != 600 || merged.Config.GetModel() != "claude-sonnet-5-5" {
		t.Fatalf("merged config %v, %v", merged, err)
	}
	if seq, err := e.svc.UpdateSessionConfig(e.ctx, e.agent, s, evt(), map[string]json.RawMessage{"askUserTimeout": nil}, user); err != nil || seq == 0 {
		t.Fatal(seq, err)
	}
	if e.settings(s).AskUserTimeout != nil {
		t.Fatal("a null change kept askUserTimeout")
	}
	for name, c := range map[string]map[string]json.RawMessage{
		"zero timeout":  {"askUserTimeout": json.RawMessage(`0`)},
		"harness":       {"harness": json.RawMessage(`"codex"`)},
		"system prompt": {"systemPrompt": json.RawMessage(`"x"`)},
	} {
		if _, err := e.svc.UpdateSessionConfig(e.ctx, e.agent, s, evt(), c, user); !refused(err, 400) {
			t.Errorf("%s: update = %v, want invalid", name, err)
		}
	}
	if _, err := e.svc.CreateSession(e.ctx, control.CreateSession{AgentID: e.agent, SessionID: ids.New("ses"), EventID: evt(), Harness: "codex",
		Config: &corev1.LayerConfig{AskUserTimeout: ptr(int64(-1))}, Requester: user}); !refused(err, 400) {
		t.Fatalf("a session with a negative timeout = %v", err)
	}
}
