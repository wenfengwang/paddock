// SPDX-License-Identifier: AGPL-3.0-only

package pgtest

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestMain(m *testing.M) { Main(m) }

func TestURLReportsBootFailure(t *testing.T) {
	const child = "PGTEST_BAD_TMPDIR"
	if os.Getenv(child) != "" {
		t.Setenv("TMPDIR", os.Args[0])
		URL(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestURLReportsBootFailure$")
	cmd.Env = append(os.Environ(), child+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "pgtest: temp dir:") || strings.Contains(string(out), "panic:") {
		t.Fatalf("startup failure: %v\n%s", err, out)
	}
}

func TestDatabasesAreIsolated(t *testing.T) {
	a := Pool(t)
	b := Pool(t)
	if _, err := a.Exec(t.Context(), "CREATE TABLE only_here (x INT)"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := b.Exec(t.Context(), "SELECT * FROM only_here"); err == nil {
		t.Fatal("a table created in one test database is visible in another")
	}
	var version string
	if err := a.QueryRow(t.Context(), "SHOW server_version").Scan(&version); err != nil || version[:3] != "17." {
		t.Fatalf("server_version = %q, %v; want 17.x", version, err)
	}
	var tz string
	if err := a.QueryRow(t.Context(), "SHOW timezone").Scan(&tz); err != nil || tz != "UTC" {
		t.Fatalf("timezone = %q, %v; want UTC", tz, err)
	}
}

func TestDatabaseDroppedAfterTest(t *testing.T) {
	var name string
	t.Run("inner", func(t *testing.T) {
		db := Pool(t)
		if err := db.QueryRow(t.Context(), "SELECT current_database()").Scan(&name); err != nil {
			t.Fatal(err)
		}
	})
	var n int
	if err := admin.QueryRow(t.Context(), "SELECT COUNT(*) FROM pg_database WHERE datname = $1", name).Scan(&n); err != nil || n != 0 {
		t.Fatalf("database %s left behind: %d, %v", name, n, err)
	}
}
