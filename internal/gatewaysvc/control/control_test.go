// SPDX-License-Identifier: AGPL-3.0-only

package control_test

import (
	"errors"
	"maps"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestAgentLifecycle(t *testing.T) {
	e := newEnv(t)
	create := e.creation(&linkv1.Definition{Harness: "claude-code", Config: &corev1.Config{Model: ptr("claude-sonnet-5-5"), Env: map[string]string{"A": "1"}}})
	create.TemplateVersion, create.IdleSleep, create.ProjectID = ptr(int64(1)), ptr(int32(900)), "prj_1"
	seq, err := e.svc.CreateAgent(e.ctx, create)
	if err != nil || seq != 1 {
		t.Fatalf("create = %d, %v", seq, err)
	}
	if again, err := e.svc.CreateAgent(e.ctx, create); err != nil || again != seq {
		t.Fatalf("a retried create = %d, %v; want %d", again, err, seq)
	}
	evs := e.events(e.agent)
	if len(evs) != 1 || evs[0].Type != "agent.lifecycle.created" || !contains(storetest.JSON(evs[0].Actor), `"usr_1"`) {
		t.Fatalf("log %v", evs)
	}
	if d := evs[0].GetData().GetAgentLifecycleCreated(); d.TemplateVersion == nil || d.GetTemplateVersion() != 1 {
		t.Fatalf("created data %v", d)
	}
	create.EventID = evt()
	if _, err := e.svc.CreateAgent(e.ctx, create); !errors.Is(err, projection.ErrRefused) {
		t.Fatalf("a second create = %v, want refused", err)
	}

	st := e.state()
	if !st.SelfEdit || st.Harness != "claude-code" || st.Config.GetModel() != "claude-sonnet-5-5" || st.Config.GetEnv()["A"] != "1" {
		t.Fatalf("state %+v", st)
	}
	if got := e.row(`SELECT own_idle_sleep::text FROM gw_agent_lifecycle WHERE agent_id = $1`, e.agent); got != "900" {
		t.Fatalf("own idle sleep %s", got)
	}

	if err := e.svc.PurgeAgent(e.ctx, e.agent); !errors.Is(err, control.ErrNotDeleted) {
		t.Fatalf("purge of a live agent = %v", err)
	}
	if _, err := e.svc.CreateSession(e.ctx, control.CreateSession{AgentID: e.agent, SessionID: ids.New("ses"), EventID: evt(), Harness: "claude-code", Requester: user}); err != nil {
		t.Fatal(err)
	}
	del := evt()
	if _, err := e.svc.DeleteAgent(e.ctx, e.agent, del, user); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DeleteAgent(e.ctx, e.agent, del, user); err != nil {
		t.Fatalf("a retried delete: %v", err)
	}
	if _, err := e.svc.DeleteAgent(e.ctx, e.agent, evt(), user); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("a second delete = %v", err)
	}
	if sts, err := e.client().GetAgentStates(e.ctx, &svcv1.GetAgentStatesRequest{AgentIds: []string{e.agent}}); err != nil || len(sts.GetStates()) != 0 {
		t.Fatalf("state of a deleted agent = %v, %v", sts, err)
	}
	if err := e.svc.UpdateAgent(e.ctx, &svcv1.UpdateAgentRequest{AgentId: e.agent, EventId: evt(), SelfEdit: ptr(false), Requester: asUser}); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("the switch of a deleted agent = %v", err)
	}
	if _, err := e.svc.CreateSession(e.ctx, control.CreateSession{AgentID: e.agent, SessionID: ids.New("ses"), EventID: evt(), Harness: "claude-code", Requester: user}); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("session of a deleted agent = %v", err)
	}

	e.db.Pool.Exec(e.ctx, `INSERT INTO gw_links (agent_id, gateway_instance, address, epoch, instance_id, last_heard) VALUES ($1, 'gw1', 'gw1', 1, 'i', now())`, e.agent)
	for range 2 {
		if err := e.svc.PurgeAgent(e.ctx, e.agent); err != nil {
			t.Fatalf("purge: %v", err)
		}
	}
	for _, table := range []string{"gw_agent_state", "gw_agent_projects", "gw_agent_directory", "gw_agent_commits", "gw_agent_packs", "gw_links", "gw_sessions", "gw_message_ids"} {
		if n := e.row(`SELECT count(*)::text FROM `+table+` WHERE agent_id = $1`, e.agent); n != "0" {
			t.Errorf("%s keeps %s rows after the purge", table, n)
		}
	}
	if _, err := e.store.Log(e.agent).Head(e.ctx); !errors.Is(err, eventstore.ErrDeleted) {
		t.Fatalf("head after purge = %v", err)
	}
	create.EventID = evt()
	if _, err := e.svc.CreateAgent(e.ctx, create); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("create of a purged id = %v", err)
	}
}

// A change that writes only rows of its own is refused as an event would be: an agent that is not there takes none.
func TestAnAgentThatIsNotThereTakesNoChange(t *testing.T) {
	e := newEnv(t)
	change := func() error {
		return e.svc.Change(e.ctx, e.agent, func(tx *eventstore.Tx) error { return control.Writable(e.ctx, tx, e.agent) })
	}
	if err := change(); !errors.Is(err, control.ErrNotFound) {
		t.Errorf("a change before the agent is created = %v", err)
	}
	e.createAgent()
	if err := change(); err != nil {
		t.Errorf("a change without an event = %v", err)
	}
	if _, err := e.svc.DeleteAgent(e.ctx, e.agent, evt(), user); err != nil {
		t.Fatal(err)
	}
	if err := change(); !errors.Is(err, control.ErrNotFound) {
		t.Errorf("a change after the agent is deleted = %v", err)
	}
}

func TestInvalidRequests(t *testing.T) {
	e := newEnv(t)
	for name, r := range map[string]control.CreateAgent{
		"agent id":       {AgentID: "x", EventID: evt(), Requester: user},
		"event id":       {AgentID: e.agent, EventID: "1", Requester: user},
		"actor":          {AgentID: e.agent, EventID: evt()},
		"system actor":   {AgentID: e.agent, EventID: evt(), Requester: control.Requester{Actor: &corev1.Actor{Kind: "system"}}},
		"external actor": {AgentID: e.agent, EventID: evt(), Requester: control.Requester{Actor: &corev1.Actor{Kind: "external"}}},
		"idle sleep":     {AgentID: e.agent, EventID: evt(), Requester: user, IdleSleep: ptr(int32(-1))},
	} {
		if _, err := e.svc.CreateAgent(e.ctx, r); !refused(err, 400) {
			t.Errorf("%s: create = %v, want invalid", name, err)
		}
	}
	if evs := e.events(e.agent); len(evs) != 0 {
		t.Fatalf("invalid requests appended %d events", len(evs))
	}
}

func TestPurgeUnknownAgent(t *testing.T) {
	e := newEnv(t)
	if err := e.svc.PurgeAgent(e.ctx, e.agent); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("purge of an agent never created = %v", err)
	}
	e.createAgent()
	if n := len(e.events(e.agent)); n != 1 {
		t.Fatalf("log of an id an earlier purge was refused has %d events", n)
	}
}

// An agent's log is purged once its sandbox is gone, with the lifecycle
// state no event records (263 sections 3.6 and 6).
func TestPurgeRemovesLifecycleState(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	touch := func() {
		t.Helper()
		if err := projection.SetDeliveryPaused(e.ctx, e.db.Pool, e.agent, true); err != nil {
			t.Fatal(err)
		}
		if err := projection.RecordWork(e.ctx, e.db.Pool, e.agent, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	touch()
	if _, err := e.svc.DeleteAgent(e.ctx, e.agent, evt(), user); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.PurgeAgent(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	touch()
	if n := e.row(`SELECT count(*)::text FROM gw_agent_lifecycle WHERE agent_id = $1`, e.agent); n != "0" {
		t.Fatalf("gw_agent_lifecycle keeps %s rows", n)
	}
	if _, _, err := e.store.Log(e.agent).Read(e.ctx, eventstore.ReadOptions{Limit: 1}); !errors.Is(err, eventstore.ErrDeleted) {
		t.Fatalf("read of a purged log: %v", err)
	}
}

func TestAPurgeThatIsCutGoesOn(t *testing.T) {
	e := newEnv(t)
	pool, cut := e.db.CutPool(t)
	svc := control.New(control.Options{Store: eventstore.New(pool, pool, e.db.Changes, eventstore.Options{PageSize: 2, Hooks: []eventstore.Hook{projection.Apply}}),
		Pool: pool, Facts: facts{}, Lifecycle: e.life})
	for n, through := 0, false; !through; n++ {
		e.agent = ids.New("agt")
		e.createAgent()
		e.createSession()
		e.createSession()
		if _, err := e.svc.DeleteAgent(e.ctx, e.agent, evt(), user); err != nil {
			t.Fatal(err)
		}
		whole := len(e.events(e.agent))
		cut.After(n)
		err := svc.PurgeAgent(e.ctx, e.agent)
		if through = !cut.Off(); through && err != nil {
			t.Fatal(err)
		}
		seen, _, err := e.store.Log(e.agent).Read(e.ctx, eventstore.ReadOptions{Limit: 1000})
		if err == nil && len(seen) != whole || err != nil && !errors.Is(err, eventstore.ErrDeleted) {
			t.Fatalf("a reader of a log whose purge was cut before statement %d sees %d of %d events: %v", n, len(seen), whole, err)
		}
		for range 2 {
			if err := svc.PurgeAgent(e.ctx, e.agent); err != nil {
				t.Fatalf("a purge after one that was cut before statement %d: %v", n, err)
			}
		}
		if left := e.db.Rows(t, e.agent); !maps.Equal(left, map[string]int{"gw_agents": 1}) {
			t.Fatalf("a purge that was cut before statement %d, and its repeat, leave %v", n, left)
		}
	}
}

func TestRetriedUpdates(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	s := e.createSession()
	set := func(model string) (string, map[string]*string) { return evt(), map[string]*string{"model": ptr(model)} }
	id, changes := set("a")
	first, err := e.svc.UpdateSessionConfig(e.ctx, e.agent, s, id, jsonChanges(changes), user)
	if err != nil || first == 0 {
		t.Fatal(first, err)
	}
	if again, err := e.svc.UpdateSessionConfig(e.ctx, e.agent, s, id, jsonChanges(changes), user); err != nil || again != first {
		t.Fatalf("an immediate settings retry = %d %v, want %d", again, err, first)
	}
	for _, m := range []string{"b", "a"} {
		if _, err := e.svc.UpdateSessionConfig(e.ctx, e.agent, s, evt(), jsonChanges(map[string]*string{"model": ptr(m)}), user); err != nil {
			t.Fatal(err)
		}
	}
	if again, err := e.svc.UpdateSessionConfig(e.ctx, e.agent, s, id, jsonChanges(changes), user); err != nil || again != first {
		t.Fatalf("a settings retry after set b, set a = %d %v, want %d", again, err, first)
	}

	meta := func(title string) map[string]*structpb.Value {
		return map[string]*structpb.Value{"title": val(t, title)}
	}
	id = evt()
	first, err = e.svc.UpdateSessionMetadata(e.ctx, e.agent, s, id, meta("a"), user)
	if err != nil || first == 0 {
		t.Fatal(first, err)
	}
	if again, err := e.svc.UpdateSessionMetadata(e.ctx, e.agent, s, id, meta("a"), user); err != nil || again != first {
		t.Fatalf("an immediate metadata retry = %d %v, want %d", again, err, first)
	}
	for _, v := range []string{"b", "a"} {
		if _, err := e.svc.UpdateSessionMetadata(e.ctx, e.agent, s, evt(), meta(v), user); err != nil {
			t.Fatal(err)
		}
	}
	if again, err := e.svc.UpdateSessionMetadata(e.ctx, e.agent, s, id, meta("a"), user); err != nil || again != first {
		t.Fatalf("a metadata retry after set b, set a = %d %v, want %d", again, err, first)
	}

	// A retry after the session is deleted still answers with the applied
	// write.
	if _, err := e.svc.DeleteSession(e.ctx, e.agent, s, evt(), user); err != nil {
		t.Fatal(err)
	}
	if again, err := e.svc.UpdateSessionMetadata(e.ctx, e.agent, s, id, meta("a"), user); err != nil || again != first {
		t.Fatalf("a metadata retry after the session's deletion = %d %v, want %d", again, err, first)
	}
}

func TestAWriteIsPreparedAgainWhenTheStateChangedMeanwhile(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	prepared := 0
	if err := e.svc.Prepared(e.ctx, e.agent, func() (func(*eventstore.Tx) error, error) {
		prepared++
		return func(*eventstore.Tx) error {
			if prepared == 1 {
				return directory.ErrStale
			}
			return nil
		}, nil
	}); err != nil || prepared != 2 {
		t.Errorf("prepared %d times: %v", prepared, err)
	}
	if err := e.svc.Change(e.ctx, e.agent, func(*eventstore.Tx) error { return directory.ErrStale }); !errors.Is(err, directory.ErrStale) {
		t.Errorf("a state that never holds still answers %v", err)
	}
}
