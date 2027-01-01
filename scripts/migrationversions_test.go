// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var migrationVersion = regexp.MustCompile(`^(\d+)_.*\.sql$`)

// duplicateMigrationVersions walks the repository at root and returns, for
// every migrations directory, each version prefix that two or more files
// share, as "dir: 0002 (a.sql, b.sql)". Two pull requests that each add the
// next version of one directory merge without a textual conflict, so this is
// the check that catches them.
func duplicateMigrationVersions(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		switch d.Name() {
		case "node_modules", ".git":
			return filepath.SkipDir
		case "migrations":
		default:
			return nil
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return err
		}
		byVersion := map[string][]string{}
		for _, e := range entries {
			if m := migrationVersion.FindStringSubmatch(e.Name()); m != nil && !e.IsDir() {
				byVersion[m[1]] = append(byVersion[m[1]], e.Name())
			}
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		for v, names := range byVersion {
			if len(names) > 1 {
				out = append(out, filepath.ToSlash(rel)+": "+v+" ("+strings.Join(names, ", ")+")")
			}
		}
		return nil
	})
	slices.Sort(out)
	return out, err
}

func TestMigrationVersionsAreUnique(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dups, err := duplicateMigrationVersions(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dups {
		t.Errorf("two migrations share a version; renumber the later one: %s", d)
	}
}

func TestDuplicateMigrationVersions(t *testing.T) {
	root := t.TempDir()
	write := func(p string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a/migrations/0001_one.sql")
	write("a/migrations/0002_two.sql")
	write("a/migrations/0002_other.sql")
	write("a/migrations/README.md")
	write("b/migrations/0002_two.sql")
	write("node_modules/x/migrations/0001_a.sql")
	write("node_modules/x/migrations/0001_b.sql")
	dups, err := duplicateMigrationVersions(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a/migrations: 0002 (0002_other.sql, 0002_two.sql)"}; !slices.Equal(dups, want) {
		t.Fatalf("duplicates %v, want %v", dups, want)
	}
}
