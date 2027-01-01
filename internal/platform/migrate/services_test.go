// SPDX-License-Identifier: AGPL-3.0-only

package migrate_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	apimigrations "github.com/wenfengwang/paddock/internal/apisvc/migrations"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
	"github.com/wenfengwang/paddock/internal/platform/jobs"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
)

type service struct {
	name   string
	fsys   fs.FS
	prefix string
}

var services = []service{
	{apimigrations.Service, apimigrations.FS(), "api_"},
	{eventstore.MigrationService, eventstore.Migrations(), "gw_"},
	{projection.MigrationService, projection.Migrations(), "gw_"},
	{directory.MigrationService, directory.Migrations(), "gw_"},
	{link.MigrationService, link.Migrations(), "gw_"},
	{inbox.MigrationService, inbox.Migrations(), "gw_"},
	{public.MigrationService, public.Migrations(), "gw_"},
	{lifecycle.MigrationService, lifecycle.Migrations(), "runtime_"},
}

var idColumns = strings.Fields(`
	api_projects.id
	api_template_versions.project_id
	api_things.project_id api_things.agent_id api_things.id
	api_template_numbers.project_id
	api_agent_registry.id api_agent_registry.project_id api_agent_registry.created_event
	api_receipts.scope
	api_usage.project_id api_usage.agent_id api_usage.session_id
	api_usage_records.id api_usage_records.project_id
	gw_agents.agent_id
	gw_events.agent_id gw_events.id gw_events.session_id gw_events.place
	gw_live.agent_id gw_live.session_id gw_live.thread_id gw_live.turn_id
	gw_agent_state.agent_id
	gw_sessions.session_id gw_sessions.agent_id gw_sessions.project_id
	gw_view_objects.session_id gw_view_objects.agent_id gw_view_objects.id gw_view_objects.parent
	gw_agent_lifecycle.agent_id
	gw_message_ids.agent_id gw_message_ids.message_id gw_message_ids.event_id gw_message_ids.session_id
	gw_links.agent_id
	gw_agent_directory.agent_id
	gw_agent_commits.agent_id gw_agent_commits.commit_id gw_agent_commits.previous gw_agent_commits.session_id
	gw_agent_skills.agent_id
	gw_agent_packs.agent_id
	gw_inbox_entries.agent_id gw_inbox_entries.name gw_inbox_entries.address gw_inbox_entries.commit_id gw_inbox_entries.told_commit
	gw_inbox_events.agent_id gw_inbox_events.name gw_inbox_events.received_event gw_inbox_events.commit_id gw_inbox_events.ended_event
	gw_inbox_ids.agent_id gw_inbox_ids.name gw_inbox_ids.session_id
	gw_receipts.scope
	runtime_sandboxes.agent_id runtime_usage_runs.agent_id`)

func relations(t *testing.T, db *pgxpool.Pool) map[string]string {
	t.Helper()
	rows, err := db.Query(t.Context(), `SELECT c.relname, c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'i', 'S') AND c.relname NOT IN ('schema_migrations', 'schema_migrations_pkey')
		AND c.relname NOT LIKE 'river\_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			t.Fatal(err)
		}
		out[name] = kind
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestServiceMigrationsApply(t *testing.T) {
	ctx := context.Background()
	db := pgtest.Pool(t)
	river := make(chan error, 1)
	go func() { river <- jobs.Migrate(ctx, db) }()
	owner := map[string]string{}
	for _, s := range services {
		before := relations(t, db)
		if err := migrate.Apply(ctx, db, s.name, s.fsys); err != nil {
			t.Fatalf("apply %s: %v", s.name, err)
		}
		after := relations(t, db)
		if err := migrate.Apply(ctx, db, s.name, s.fsys); err != nil {
			t.Fatalf("apply %s again: %v", s.name, err)
		}
		if again := relations(t, db); len(again) != len(after) {
			t.Fatalf("applying %s again changed the schema: %d relations, then %d", s.name, len(after), len(again))
		}
		created := 0
		for name, kind := range after {
			if _, ok := before[name]; ok {
				continue
			}
			created++
			owner[name] = s.name
			if !strings.HasPrefix(name, s.prefix) {
				t.Errorf("%s (kind %s) of %s lacks the prefix %s", name, kind, s.name, s.prefix)
			}
		}
		if created == 0 {
			t.Errorf("%s created nothing", s.name)
		}
	}
	if err := <-river; err != nil {
		t.Fatalf("river migrations: %v", err)
	}
	if err := jobs.Migrate(ctx, db); err != nil {
		t.Fatalf("river migrations again: %v", err)
	}
	columns := map[string]string{}
	rows, err := db.Query(ctx, `SELECT table_name, column_name, COALESCE(collation_name, '') FROM information_schema.columns WHERE table_schema = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var table, column, collation string
		if err := rows.Scan(&table, &column, &collation); err != nil {
			t.Fatal(err)
		}
		columns[table+"."+column] = collation
	}
	for _, c := range idColumns {
		if got, ok := columns[c]; !ok || got != "C" {
			t.Errorf("ID column %s: collation %q, present %v; want C", c, got, ok)
		}
	}
	var persistence string
	if err := db.QueryRow(ctx, "SELECT relpersistence::text FROM pg_class WHERE relname = 'gw_live'").Scan(&persistence); err != nil || persistence != "u" {
		t.Fatalf("gw_live persistence = %q, %v; want unlogged", persistence, err)
	}
}

func TestRiverMigratesAfterServices(t *testing.T) {
	ctx := context.Background()
	db := pgtest.Pool(t)
	for _, s := range services {
		if err := migrate.Apply(ctx, db, s.name, s.fsys); err != nil {
			t.Fatal(err)
		}
	}
	if err := jobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(ctx, "SELECT COUNT(*) FROM river_migration").Scan(&n); err != nil || n == 0 {
		t.Fatalf("river_migration rows %d (%v)", n, err)
	}
}
