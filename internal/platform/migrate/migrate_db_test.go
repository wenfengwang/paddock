// SPDX-License-Identifier: AGPL-3.0-only

package migrate

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/platform/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func TestApply(t *testing.T) {
	ctx := context.Background()
	db := pgtest.Pool(t)
	service := "migrate_test"

	first := fstest.MapFS{"0001_create.sql": {Data: []byte("CREATE TABLE migrate_test_t (a INT);\nINSERT INTO migrate_test_t VALUES (1);")}}
	if err := Apply(ctx, db, service, first); err != nil {
		t.Fatalf("apply first: %v", err)
	}
	if err := Apply(ctx, db, service, first); err != nil {
		t.Fatalf("apply first again: %v", err)
	}
	second := fstest.MapFS{
		"0001_create.sql": first["0001_create.sql"],
		"0002_more.sql":   {Data: []byte("INSERT INTO migrate_test_t VALUES (2);")},
	}
	if err := Apply(ctx, db, service, second); err != nil {
		t.Fatalf("apply second: %v", err)
	}
	if n := count(t, db, "SELECT COUNT(*) FROM migrate_test_t"); n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}
	if n := count(t, db, "SELECT COUNT(*) FROM schema_migrations WHERE service = 'migrate_test'"); n != 2 {
		t.Fatalf("recorded migrations = %d, want 2", n)
	}

	bad := fstest.MapFS{
		"0001_create.sql": first["0001_create.sql"],
		"0002_more.sql":   second["0002_more.sql"],
		"0003_bad.sql":    {Data: []byte("CREATE TABLE migrate_test_half (a INT);\nTHIS IS NOT SQL;")},
	}
	if err := Apply(ctx, db, service, bad); err == nil || !strings.Contains(err.Error(), "0003_bad.sql") {
		t.Fatalf("apply bad = %v, want an error that names the file", err)
	}
	if n := count(t, db, "SELECT COUNT(*) FROM schema_migrations WHERE service = 'migrate_test'"); n != 2 {
		t.Fatalf("a failed migration was recorded: %d", n)
	}
	if n := count(t, db, "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'migrate_test_half'"); n != 0 {
		t.Fatal("a failed migration left part of its changes")
	}
}

func TestApplyRunsFunctionBodies(t *testing.T) {
	ctx := context.Background()
	db := pgtest.Pool(t)
	fsys := fstest.MapFS{"0001_fn.sql": {Data: []byte(`CREATE FUNCTION migrate_test_f() RETURNS INT AS $$
BEGIN
  RETURN 1;
END;
$$ LANGUAGE plpgsql;`)}}
	if err := Apply(ctx, db, "migrate_fn", fsys); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if n := count(t, db, "SELECT migrate_test_f()"); n != 1 {
		t.Fatalf("f() = %d", n)
	}
}

func TestApplyConcurrentServices(t *testing.T) {
	ctx := context.Background()
	db := pgtest.Pool(t)
	services := []string{"migrate_conc_a", "migrate_conc_b", "migrate_conc_c"}
	servers := append(services, services...)
	errs := make(chan error, len(servers))
	for _, s := range servers {
		go func() {
			fsys := fstest.MapFS{
				"0001_create.sql": {Data: []byte("CREATE TABLE " + s + "_t (a INT);")},
				"0002_index.sql":  {Data: []byte("CREATE INDEX " + s + "_i ON " + s + "_t (a);")},
			}
			errs <- Apply(ctx, db, s, fsys)
		}()
	}
	for range servers {
		if err := <-errs; err != nil {
			t.Errorf("apply: %v", err)
		}
	}
	if n := count(t, db, "SELECT COUNT(*) FROM schema_migrations"); n != 2*len(services) {
		t.Fatalf("recorded migrations = %d, want %d", n, 2*len(services))
	}
}

func TestApplySharesOneLock(t *testing.T) {
	ctx := context.Background()
	db := pgtest.Pool(t)
	holder, err := db.Acquire(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer holder.Release()
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_lock($1)", lockKey); err != nil {
		t.Fatalf("take lock: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- Apply(ctx, db, "migrate_lock_test", fstest.MapFS{}) }()
	select {
	case err := <-done:
		t.Fatalf("Apply returned while another service held the migration lock: %v", err)
	case <-time.After(time.Second):
	}
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_unlock($1)", lockKey); err != nil {
		t.Fatalf("release lock: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("apply: %v", err)
	}
}

var guardFiles = fstest.MapFS{
	"0001_create.sql": {Data: []byte("CREATE TABLE guard_t (a INT);")},
	"0002_seed.sql":   {Data: []byte("INSERT INTO guard_t VALUES (2);")},
	"0003_more.sql":   {Data: []byte("INSERT INTO guard_t VALUES (3);")},
}

func recordedNames(t *testing.T, db *pgxpool.Pool, service string) string {
	t.Helper()
	rows, err := db.Query(t.Context(), "SELECT name FROM schema_migrations WHERE service = $1 ORDER BY version", service)
	if err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan: %v", err)
		}
		names = append(names, n)
	}
	return strings.Join(names, ",")
}

func TestApplyFreshDatabase(t *testing.T) {
	ctx := context.Background()
	db := pgtest.Pool(t)
	if err := Apply(ctx, db, "guard", guardFiles); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := recordedNames(t, db, "guard"); got != "0001_create,0002_seed,0003_more" {
		t.Fatalf("recorded = %s", got)
	}
	if n := count(t, db, "SELECT COUNT(*) FROM guard_t"); n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}
}

func applyUnchanged(t *testing.T, db *pgxpool.Pool, files fstest.MapFS) error {
	t.Helper()
	state := func() string {
		var s string
		if err := db.QueryRow(t.Context(), `SELECT json_build_object(
			'history', (SELECT json_agg(m ORDER BY version) FROM schema_migrations m WHERE service = 'guard'),
			'rows', (SELECT json_agg(a ORDER BY a) FROM guard_t))`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := state()
	err := Apply(t.Context(), db, "guard", files)
	if after := state(); after != before {
		t.Fatalf("apply changed the database: before %s, after %s", before, after)
	}
	return err
}

func TestApplyUpToDateDatabase(t *testing.T) {
	db := pgtest.Pool(t)
	if err := Apply(t.Context(), db, "guard", guardFiles); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := applyUnchanged(t, db, guardFiles); err != nil {
		t.Fatalf("apply again: %v", err)
	}
}

func TestApplyPrefixAppliesTheRest(t *testing.T) {
	ctx := context.Background()
	db := pgtest.Pool(t)
	prefix := fstest.MapFS{"0001_create.sql": guardFiles["0001_create.sql"]}
	if err := Apply(ctx, db, "guard", prefix); err != nil {
		t.Fatalf("apply prefix: %v", err)
	}
	if err := Apply(ctx, db, "guard", guardFiles); err != nil {
		t.Fatalf("apply rest: %v", err)
	}
	if got := recordedNames(t, db, "guard"); got != "0001_create,0002_seed,0003_more" {
		t.Fatalf("recorded = %s", got)
	}
	if n := count(t, db, "SELECT COUNT(*) FROM guard_t"); n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}
}

func refused(t *testing.T, db *pgxpool.Pool, files fstest.MapFS, wantInError ...string) {
	t.Helper()
	err := applyUnchanged(t, db, files)
	if err == nil {
		t.Fatal("apply = nil error, want a refusal")
	}
	for _, want := range append([]string{"migrate guard: schema_migrations does not match"}, wantInError...) {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
	for _, unwanted := range []string{"created by another", "reset", "drop", "recreate", "upgrade"} {
		if strings.Contains(strings.ToLower(err.Error()), unwanted) {
			t.Fatalf("error %q contains %q", err, unwanted)
		}
	}
}

func TestApplyRefusesRecordedVersionsWithoutFile(t *testing.T) {
	db := pgtest.Pool(t)
	if err := Apply(context.Background(), db, "guard", guardFiles); err != nil {
		t.Fatalf("apply: %v", err)
	}
	baseline := fstest.MapFS{
		"0001_create.sql": guardFiles["0001_create.sql"],
		"0002_other.sql":  {Data: []byte("CREATE TABLE guard_never (a INT);")},
	}
	refused(t, db, baseline, "recorded: 0001_create.sql, 0002_seed.sql, 0003_more.sql; embedded: 0001_create.sql, 0002_other.sql")
	if n := count(t, db, "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'guard_never'"); n != 0 {
		t.Fatal("a refused database was migrated")
	}
}

func TestApplyRefusesAMissingFileBelowTheLatestVersion(t *testing.T) {
	db := pgtest.Pool(t)
	if err := Apply(t.Context(), db, "guard", guardFiles); err != nil {
		t.Fatalf("apply: %v", err)
	}
	files := fstest.MapFS{
		"0001_create.sql": guardFiles["0001_create.sql"],
		"0003_more.sql":   guardFiles["0003_more.sql"],
		"0004_next.sql":   {Data: []byte("INSERT INTO guard_t VALUES (4);")},
	}
	refused(t, db, files, "recorded: 0001_create.sql, 0002_seed.sql, 0003_more.sql; embedded: 0001_create.sql, 0003_more.sql, 0004_next.sql")
}

func TestApplyRefusesANewerDatabaseWithUpgradeAdvice(t *testing.T) {
	db := pgtest.Pool(t)
	if err := Apply(context.Background(), db, "guard", guardFiles); err != nil {
		t.Fatalf("apply: %v", err)
	}
	older := fstest.MapFS{
		"0001_create.sql": guardFiles["0001_create.sql"],
		"0002_seed.sql":   guardFiles["0002_seed.sql"],
	}
	err := applyUnchanged(t, db, older)
	if err == nil {
		t.Fatal("apply = nil error, want a refusal")
	}
	for _, want := range []string{"migrate guard:", "0003_more.sql", "older than the database", "upgrade the binary"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
	for _, unwanted := range []string{"reset", "drop", "recreate"} {
		if strings.Contains(err.Error(), unwanted) {
			t.Fatalf("error %q advises %q", err, unwanted)
		}
	}
}

func TestApplyRefusesARenamedVersion(t *testing.T) {
	db := pgtest.Pool(t)
	if err := Apply(context.Background(), db, "guard", fstest.MapFS{"0001_create.sql": guardFiles["0001_create.sql"]}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	renamed := fstest.MapFS{
		"0001_baseline.sql": guardFiles["0001_create.sql"],
		"0002_seed.sql":     guardFiles["0002_seed.sql"],
	}
	refused(t, db, renamed, "recorded: 0001_create.sql; embedded: 0001_baseline.sql, 0002_seed.sql")
}

func TestApplyRefusesAGapInTheRecordedVersions(t *testing.T) {
	db := pgtest.Pool(t)
	without2 := fstest.MapFS{
		"0001_create.sql": guardFiles["0001_create.sql"],
		"0003_more.sql":   guardFiles["0003_more.sql"],
	}
	if err := Apply(context.Background(), db, "guard", without2); err != nil {
		t.Fatalf("apply: %v", err)
	}
	refused(t, db, guardFiles, "recorded: 0001_create.sql, 0003_more.sql; embedded: 0001_create.sql, 0002_seed.sql, 0003_more.sql")
}

func count(t *testing.T, db *pgxpool.Pool, q string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(t.Context(), q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}
