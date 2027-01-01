// SPDX-License-Identifier: AGPL-3.0-only

package control_test

import (
	"errors"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestCreateSession(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	meta, _ := structpb.NewStruct(map[string]any{"title": "Fix the flaky test"})
	r := control.CreateSession{AgentID: e.agent, SessionID: ids.New("ses"), EventID: evt(), Harness: "codex", ExternalID: ptr("pr-42"), Cwd: ptr("/work"),
		Config: &corev1.LayerConfig{Model: ptr("claude-opus-5-5")}, Metadata: meta, SystemPrompt: ptr("You review pull requests."), Requester: user}
	seq, err := e.svc.CreateSession(e.ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := e.svc.CreateSession(e.ctx, r); err != nil || again != seq {
		t.Fatalf("a retried create = %d, %v", again, err)
	}
	ev := e.last()
	if ev.Type != "session.lifecycle.created" || *ev.SessionId != r.SessionID || contains(storetest.JSON(ev.Data), "pull requests") {
		t.Fatalf("event %s %s: the system prompt must be in no event", ev.Type, ev.Data)
	}
	d := ev.GetData().GetSessionLifecycleCreated()
	if d.GetHarness() != "codex" || d.GetExternalId() != "pr-42" || d.GetCwd() != "/work" || d.GetConfig().GetModel() != "claude-opus-5-5" || d.GetMetadata().GetFields()["title"].GetStringValue() == "" {
		t.Fatalf("created data %v", d)
	}
	st, err := projection.SessionState(e.ctx, e.db.Pool, r.SessionID, 0)
	if err != nil || st.GetSystemPrompt() != "You review pull requests." || st.GetCwd() != "/work" || st.GetConfig().GetModel() != "claude-opus-5-5" || st.GetHarness() != "codex" {
		t.Fatalf("session state %v, %v", st, err)
	}
	if got := e.row(`SELECT created_seq::text FROM gw_sessions WHERE session_id = $1`, r.SessionID); got != "2" {
		t.Fatalf("created_seq %s", got)
	}

	dup := r
	dup.SessionID, dup.EventID, dup.SystemPrompt = ids.New("ses"), evt(), nil
	if seq, err := e.svc.CreateSession(e.ctx, dup); err != nil || seq != 0 {
		t.Fatalf("a second live session with key pr-42 = %d, %v", seq, err)
	}
	for name, bad := range map[string]control.CreateSession{
		"harness":   {AgentID: e.agent, SessionID: ids.New("ses"), EventID: evt(), Harness: "claude", Requester: user},
		"empty key": {AgentID: e.agent, SessionID: ids.New("ses"), EventID: evt(), Harness: "codex", ExternalID: ptr(""), Requester: user},
	} {
		if _, err := e.svc.CreateSession(e.ctx, bad); !refused(err, 400) {
			t.Errorf("%s: create = %v, want invalid", name, err)
		}
	}
	if _, err := e.svc.CreateSession(e.ctx, control.CreateSession{AgentID: ids.New("agt"), SessionID: ids.New("ses"), EventID: evt(), Harness: "claude-code", Requester: user}); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("a session of an unknown agent = %v", err)
	}
	def := e.createSession(func(r *control.CreateSession) { r.Harness = "" })
	if d := e.last().GetData().GetSessionLifecycleCreated(); d.GetHarness() != "claude-code" || *e.last().SessionId != def {
		t.Fatalf("a session that names no harness runs %q, want the one of paddock.yaml", d.GetHarness())
	}
}

func TestSessionSettings(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	s := e.createSession()
	set := func(changes map[string]*string) (int64, error) {
		return e.svc.UpdateSessionConfig(e.ctx, e.agent, s, evt(), jsonChanges(changes), user)
	}
	if _, err := set(map[string]*string{"model": ptr("m1"), "permissionMode": ptr("auto")}); err != nil {
		t.Fatal(err)
	}
	ev := e.last()
	both := &corev1.LayerConfig{Model: ptr("m1"), PermissionMode: ptr("auto")}
	if c := ev.GetData().GetSessionConfigUpdated(); ev.Type != "session.config.updated" || !proto.Equal(c.GetFrom(), &corev1.LayerConfig{}) || !proto.Equal(c.GetTo(), both) {
		t.Fatalf("settings event %s %v", ev.Type, c)
	}
	if st := e.settings(s); st.GetModel() != "m1" || st.GetPermissionMode() != "auto" {
		t.Fatalf("settings %v", st)
	}
	if seq, err := set(map[string]*string{"model": ptr("m1"), "permissionMode": nil}); err != nil || seq == 0 {
		t.Fatalf("set = %d %v", seq, err)
	}
	if c := e.last().GetData().GetSessionConfigUpdated(); !proto.Equal(c.GetFrom(), both) || !proto.Equal(c.GetTo(), &corev1.LayerConfig{Model: ptr("m1")}) {
		t.Fatalf("the settings before and after: %v", c)
	}
	if seq, err := set(map[string]*string{"model": ptr("m1")}); err != nil || seq != 0 {
		t.Fatalf("a set that changes nothing = %d %v", seq, err)
	}
	for name, changes := range map[string]map[string]*string{
		"system prompt": {"systemPrompt": ptr("x")},
		"empty model":   {"model": ptr("")},
	} {
		if _, err := set(changes); !refused(err, 400) {
			t.Errorf("%s: set = %v, want invalid", name, err)
		}
	}
	if _, err := e.svc.UpdateSessionConfig(e.ctx, ids.New("agt"), s, evt(), jsonChanges(map[string]*string{"model": ptr("m2")}), user); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("a set through another agent = %v", err)
	}
}

func TestSessionMetadata(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	s := e.createSession()
	if _, err := e.svc.UpdateSessionMetadata(e.ctx, e.agent, s, evt(), map[string]*structpb.Value{"title": val(t, "Hello"), "pinned": val(t, true)}, user); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.UpdateSessionMetadata(e.ctx, e.agent, s, evt(), map[string]*structpb.Value{"title": nil, "pinned": val(t, true)}, user); err != nil {
		t.Fatal(err)
	}
	c := e.last().GetData().GetSessionMetadataUpdated().GetChanges()
	if len(c) != 1 || c["title"].GetFrom().GetStringValue() != "Hello" || c["title"].GetTo().GetNullValue() != structpb.NullValue_NULL_VALUE {
		t.Fatalf("metadata changes %v", c)
	}
	if got := e.row(`SELECT metadata::text FROM gw_sessions WHERE session_id = $1`, s); got != `{"pinned": true}` {
		t.Fatalf("metadata %s", got)
	}
}

func TestDeleteSession(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	s := e.createSession(func(r *control.CreateSession) { r.ExternalID = ptr("k") })
	id := evt()
	seq, err := e.svc.DeleteSession(e.ctx, e.agent, s, id, user)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := e.svc.DeleteSession(e.ctx, e.agent, s, id, user); err != nil || again != seq {
		t.Fatalf("a retried delete = %d %v", again, err)
	}
	if _, err := e.svc.DeleteSession(e.ctx, e.agent, s, evt(), user); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("a second delete = %v", err)
	}
	if _, err := e.svc.UpdateSessionConfig(e.ctx, e.agent, s, evt(), jsonChanges(map[string]*string{"model": ptr("m")}), user); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("settings of a deleted session = %v", err)
	}
	if got, err := projection.ReadSession(e.ctx, e.db.Pool, s); err != nil || !got.Deleted {
		t.Fatalf("a deleted session reads %v, %v", got, err)
	}
	e.createSession(func(r *control.CreateSession) { r.ExternalID = ptr("k") })
}

func TestCreateSessionWithATakenKey(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	s := e.createSession(func(r *control.CreateSession) { r.ExternalID = ptr("k") })
	e.live(&linkv1.Definition{}) // its paddock.yaml names no harness any more
	for _, harness := range []string{"codex", ""} {
		other := ids.New("ses")
		seq, err := e.svc.CreateSession(e.ctx, control.CreateSession{AgentID: e.agent, SessionID: other, EventID: evt(), Harness: harness, ExternalID: ptr("k"), Requester: user})
		if err != nil || seq != 0 {
			t.Fatalf("a taken key with the harness %q = %d, %v", harness, seq, err)
		}
		if found, err := projection.SessionByKey(e.ctx, e.db.Pool, e.agent, "k"); err != nil || found != s {
			t.Fatalf("the key's session %s, %v; want %s", found, err, s)
		}
		if got := e.row(`SELECT count(*)::text FROM gw_sessions WHERE session_id = $1`, other); got != "0" {
			t.Fatalf("the refused create made session %s", other)
		}
	}
}

func TestCreateSessionWithAnEnabledOnlyEntry(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	off := func(name string) *corev1.LayerConfig {
		return &corev1.LayerConfig{McpServers: []*corev1.LayerMCPServer{{Entry: &corev1.LayerMCPServer_EnabledOnly{EnabledOnly: &corev1.EnabledOnlyEntry{Name: name}}}}}
	}
	ghost := control.CreateSession{AgentID: e.agent, SessionID: ids.New("ses"), EventID: evt(), Harness: "codex", Config: off("ghost"), Requester: user}
	if _, err := e.svc.CreateSession(e.ctx, ghost); !refused(err, 404) {
		t.Fatalf("an enabled-only entry no lower layer defines = %v, want 404", err)
	}
	e.live(&linkv1.Definition{Config: &corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "github", Kind: "http", Url: "https://mcp.example.com/github", Enabled: true}}}})
	s := e.createSession(func(r *control.CreateSession) { r.Config = off("github"); r.ExternalID = ptr("t1") })
	d := e.last().GetData().GetSessionLifecycleCreated()
	if eo := d.GetConfig().GetMcpServers()[0].GetEnabledOnly(); eo.GetName() != "github" || eo.GetEnabled() {
		t.Fatalf("created config %v", d.GetConfig())
	}
	st, err := projection.SessionState(e.ctx, e.db.Pool, s, 0)
	if err != nil || !proto.Equal(st.GetConfig(), off("github")) {
		t.Fatalf("session state %v, %v", st, err)
	}
	e.live(&linkv1.Definition{})
	retry := control.CreateSession{AgentID: e.agent, SessionID: ids.New("ses"), EventID: evt(), Harness: "claude-code", ExternalID: ptr("t1"), Config: off("github"), Requester: user}
	if seq, err := e.svc.CreateSession(e.ctx, retry); err != nil || seq != 0 {
		t.Fatalf("a create whose external id finds a live session = %d, %v, want the session found", seq, err)
	}
}
