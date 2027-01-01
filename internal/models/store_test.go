// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	apimigrations "github.com/wenfengwang/paddock/internal/apisvc/migrations"
	"github.com/wenfengwang/paddock/internal/apisvc/modelproviders"
	"github.com/wenfengwang/paddock/internal/models/vendors"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/secretbox"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func TestStore(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Pool(t)
	if err := migrate.Apply(ctx, pool, apimigrations.Service, apimigrations.FS()); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	sealed, err := secretbox.Seal(key, projectID+"/acme", "sk-project")
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO api_projects (id, name, created_at) VALUES ($1, 'test', now())`, projectID)
	const then = "2026-01-01T00:00:00.000Z"
	acme := &publicv1.ModelProvider{Name: "acme", Kind: "openai", BaseUrl: proto.String("https://llm.example.com"), KeyPreview: "sk-…ject",
		Models: []*publicv1.ProviderModel{{Id: "m1"}, {Id: "m2"}}, Status: statusOK, StatusChangedAt: then, CreatedAt: then, UpdatedAt: then}
	if err := modelproviders.Providers.Add(ctx, pool, projectID, acme.Name, acme, sealed); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO api_agent_registry (id, project_id, template_name, sandbox_provider, created_event, state, created_at)
VALUES ('agt_live', $1, 't', 'e2b', 'evt_1', 'active', now()), ('agt_gone', $1, 't', 'e2b', 'evt_2', 'deleted', now())`, projectID)

	s := Store{DB: pool, EncryptionKey: key}
	p, err := s.Provider(ctx, projectID, "acme")
	if err != nil || p == nil {
		t.Fatalf("Provider = %v, %v", p, err)
	}
	if p.APIKey != "sk-project" || p.Kind != vendors.OpenAI || p.BaseURL != "https://llm.example.com" ||
		len(p.Models) != 2 || p.Status != statusOK {
		t.Fatalf("provider %+v", p)
	}
	if p, err := s.Provider(ctx, projectID, "none"); p != nil || err != nil {
		t.Fatalf("a missing provider: %v, %v", p, err)
	}
	if _, err := (Store{DB: pool, EncryptionKey: make([]byte, 32)}).Provider(ctx, projectID, "acme"); err == nil {
		t.Fatal("a key sealed with another encryption key opened")
	}

	type row struct {
		status    string
		lastError sql.NullString
		changedAt time.Time
	}
	read := func() row {
		t.Helper()
		var r row
		if err := pool.QueryRow(ctx, `SELECT doc->>'status', doc->>'lastError', (doc->>'statusChangedAt')::timestamptz FROM api_things WHERE project_id = $1 AND id = 'acme'`,
			projectID).Scan(&r.status, &r.lastError, &r.changedAt); err != nil {
			t.Fatal(err)
		}
		return r
	}
	initial := read().changedAt
	if err := s.SetStatus(ctx, projectID, "acme", statusFailing, "rejected"); err != nil {
		t.Fatal(err)
	}
	failing := read()
	if failing.status != statusFailing || failing.lastError.String != "rejected" || !failing.changedAt.After(initial) {
		t.Fatalf("after failing: %+v, initial change at %s", failing, initial)
	}
	if err := s.SetStatus(ctx, projectID, "acme", statusFailing, "rejected again"); err != nil {
		t.Fatal(err)
	}
	if again := read(); again != failing {
		t.Fatalf("a write of the same status changed the row: %+v, was %+v", again, failing)
	}
	if err := s.SetStatus(ctx, projectID, "acme", statusOK, ""); err != nil {
		t.Fatal(err)
	}
	if ok := read(); ok.status != statusOK || ok.lastError.Valid || ok.changedAt.Before(failing.changedAt) || ok.changedAt.Equal(initial) {
		t.Fatalf("after ok: %+v, failing at %s", ok, failing.changedAt)
	}

	for id, want := range map[string]bool{"agt_live": true, "agt_gone": false, "agt_none": false} {
		if live, err := s.AgentLive(ctx, id); err != nil || live != want {
			t.Errorf("AgentLive(%s) = %v, %v, want %v", id, live, err, want)
		}
	}
}
