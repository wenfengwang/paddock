// SPDX-License-Identifier: AGPL-3.0-only

package sandboxproviders_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/apisvc/migrations"
	"github.com/wenfengwang/paddock/internal/apisvc/sandboxproviders"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

var key = bytes.Repeat([]byte{7}, 32)

func newDB(t *testing.T) (*pgxpool.Pool, string, string) {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	if err := migrate.Apply(ctx, pool, migrations.Service, migrations.FS()); err != nil {
		t.Fatal(err)
	}
	a, b := ids.New("prj"), ids.New("prj")
	for _, p := range []string{a, b} {
		if _, err := pool.Exec(ctx, `INSERT INTO api_projects (id, name, created_at) VALUES ($1, 'test', now())`, p); err != nil {
			t.Fatal(err)
		}
	}
	return pool, a, b
}

func add(t *testing.T, db *pgxpool.Pool, project, name, config string) (string, []byte) {
	t.Helper()
	p := &publicv1.SandboxProvider{Id: ids.New("sbp"), Name: name, Kind: "e2b", Config: &publicv1.SandboxProvider_E2B{E2B: &publicv1.E2BProviderConfig{}}}
	sealed, err := sandboxproviders.Seal(key, project, p.Id, config)
	if err == nil {
		err = sandboxproviders.Providers.Add(t.Context(), db, project, p.Id, p, sealed)
	}
	if err != nil {
		t.Fatal(err)
	}
	return p.Id, sealed
}

func TestConfigOpensOnlyForItsOwnRow(t *testing.T) {
	db, project, other := newDB(t)
	ctx := t.Context()
	config := `{"apiKey":"e2b_secret","template":"paddock-base"}`
	id, sealed := add(t, db, project, "first", config)
	if bytes.Contains(sealed, []byte("e2b_secret")) {
		t.Fatal("the configuration is stored in the clear")
	}
	if kind, got, err := sandboxproviders.Share(ctx, db, key, id); err != nil || kind != "e2b" || got != config {
		t.Fatalf("Share = %s, %s, %v, want the created instance", kind, got, err)
	}
	if kind, got, err := sandboxproviders.Share(ctx, db, key, ids.New("sbp")); err != nil || kind+got != "" {
		t.Fatalf("Share(unknown) = %s, %s, %v, want nothing", kind, got, err)
	}

	moved, _ := add(t, db, project, "second", `{"apiKey":"other","template":"t"}`)
	if _, err := db.Exec(ctx, `UPDATE api_things SET sealed = $1 WHERE id = $2`, sealed, moved); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sandboxproviders.Share(ctx, db, key, moved); err == nil {
		t.Fatal("a configuration moved to another id of the project opened")
	}
	if _, err := db.Exec(ctx, `UPDATE api_things SET project_id = $1 WHERE id = $2`, other, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sandboxproviders.Share(ctx, db, key, id); err == nil {
		t.Fatal("a configuration moved to another project opened")
	}
	if _, _, err := sandboxproviders.Share(ctx, db, bytes.Repeat([]byte{8}, 32), moved); err == nil {
		t.Fatal("a configuration opened under another key")
	}
}
