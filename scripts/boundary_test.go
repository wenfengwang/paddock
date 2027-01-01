// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const rootModule = "github.com/wenfengwang/paddock"

// serviceDirs are the three services' directories
// (design/spec/263-server-and-protocol.md section 2.1). Each owns the
// tables its migrations create.
var serviceDirs = map[string]string{
	"internal/apisvc":     "api",
	"internal/gatewaysvc": "gateway",
	"internal/runtimesvc": "runtime",
}

// boundaryViolation is a service package that reaches another service's
// data other than through its internal API.
type boundaryViolation struct {
	dir     string // the package directory, relative to the root
	service string // the service it reaches
	what    string
}

// checkBoundaries walks the repository at root and returns every package of
// a service that names another service's table in its SQL or Go strings,
// imports another service's package, or imports a shared package that
// names another service's tables (section 2.3, "Enforcement").
func checkBoundaries(root string) ([]boundaryViolation, error) {
	owner, err := tableOwners(root)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(owner))
	for t := range owner {
		names = append(names, regexp.QuoteMeta(t))
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	tableRE := regexp.MustCompile(`\b(` + strings.Join(names, "|") + `)\b`)

	type pkg struct {
		service string
		files   []string
		tables  map[string]bool // tables named by its non-test Go files
	}
	pkgs := map[string]*pkg{}
	var violations []boundaryViolation
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata" || name == "vendor") {
				return filepath.SkipDir
			}
			if p != root {
				if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		dir := path.Dir(rel)
		svc := serviceOf(dir)
		switch {
		case strings.HasSuffix(name, ".sql") && svc != "":
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for _, t := range tableRE.FindAllString(string(b), -1) {
				if owner[t] != svc {
					violations = append(violations, boundaryViolation{dir, owner[t], rel + " names " + t})
				}
			}
		case strings.HasSuffix(name, ".go"):
			if pkgs[dir] == nil {
				pkgs[dir] = &pkg{service: svc, tables: map[string]bool{}}
			}
			pkgs[dir].files = append(pkgs[dir].files, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	fset := token.NewFileSet()
	imports := map[string][]string{}
	shared := map[string][]string{} // the shared packages each shared package's non-test files import
	for dir, pk := range pkgs {
		for _, rel := range pk.files {
			f, err := parser.ParseFile(fset, filepath.Join(root, rel), nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			test := strings.HasSuffix(rel, "_test.go")
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				for _, t := range tableRE.FindAllString(s, -1) {
					if !test {
						pk.tables[t] = true
					}
					if pk.service != "" && owner[t] != pk.service {
						violations = append(violations, boundaryViolation{dir, owner[t], fmt.Sprintf("%s:%d names %s", rel, fset.Position(lit.Pos()).Line, t)})
					}
				}
				return true
			})
			for _, imp := range f.Imports {
				ip, err := strconv.Unquote(imp.Path.Value)
				if err != nil || !strings.HasPrefix(ip, rootModule+"/") {
					continue
				}
				target := strings.TrimPrefix(ip, rootModule+"/")
				switch {
				case pk.service != "":
					imports[dir] = append(imports[dir], rel+"\x00"+target)
				case !test && serviceOf(target) == "":
					shared[dir] = append(shared[dir], target)
				}
			}
		}
	}
	// reached is the tables a shared package names, itself or through the
	// shared packages it imports, at any depth.
	reachedTables := map[string]map[string]bool{}
	var reached func(dir string, visiting map[string]bool) map[string]bool
	reached = func(dir string, visiting map[string]bool) map[string]bool {
		if r, ok := reachedTables[dir]; ok {
			return r
		}
		out := map[string]bool{}
		if pkgs[dir] == nil || visiting[dir] {
			return out
		}
		visiting[dir] = true
		for t := range pkgs[dir].tables {
			out[t] = true
		}
		for _, target := range shared[dir] {
			for t := range reached(target, visiting) {
				out[t] = true
			}
		}
		delete(visiting, dir)
		reachedTables[dir] = out
		return out
	}
	for dir, list := range imports {
		svc := pkgs[dir].service
		for _, entry := range list {
			rel, target, _ := strings.Cut(entry, "\x00")
			if other := serviceOf(target); other != "" {
				if other != svc {
					violations = append(violations, boundaryViolation{dir, other, rel + " imports " + target})
				}
				continue
			}
			for t := range reached(target, map[string]bool{}) {
				if owner[t] != svc {
					violations = append(violations, boundaryViolation{dir, owner[t], rel + " imports " + target + ", which names " + t})
				}
			}
		}
	}
	sort.Slice(violations, func(i, j int) bool {
		a, b := violations[i], violations[j]
		if a.dir != b.dir {
			return a.dir < b.dir
		}
		return a.what < b.what
	})
	return violations, nil
}

func serviceOf(dir string) string {
	for prefix, svc := range serviceDirs {
		if dir == prefix || strings.HasPrefix(dir, prefix+"/") {
			return svc
		}
	}
	return ""
}

var createTableRE = regexp.MustCompile(`(?i)CREATE\s+(?:UNLOGGED\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-z_][a-z0-9_]*)`)

// tableOwners reads the tables each service's migrations create.
func tableOwners(root string) (map[string]string, error) {
	owner := map[string]string{}
	for dir, svc := range serviceDirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".sql") {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for _, m := range createTableRE.FindAllStringSubmatch(string(b), -1) {
				t := strings.ToLower(m[1])
				if prev, ok := owner[t]; ok && prev != svc {
					return fmt.Errorf("table %s is created by both %s and %s", t, prev, svc)
				}
				owner[t] = svc
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	return owner, nil
}

func TestServiceBoundaries(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	violations, err := checkBoundaries(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range violations {
		t.Errorf("%s reaches the %s service's data: %s; go through its internal API (263 section 2.3)", v.dir, v.service, v.what)
	}
}

func TestCheckBoundaries(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"internal/apisvc/migrations/0001.sql":      "CREATE TABLE api_things (id text);",
		"internal/apisvc/things/things.go":         "package things\n\nconst Q = \"SELECT id FROM api_things\"\n",
		"internal/gatewaysvc/migrations/0001.sql":  "CREATE UNLOGGED TABLE IF NOT EXISTS gw_rows (id text);\nCREATE INDEX x ON api_things (id);",
		"internal/gatewaysvc/own/own.go":           "package own\n\nconst Q = \"SELECT id FROM gw_rows WHERE kind = 'api_thing'\"\n",
		"internal/gatewaysvc/reads/reads.go":       "package reads\n\nconst Q = `SELECT id FROM api_things`\n",
		"internal/gatewaysvc/imports/imports.go":   "package imports\n\nimport _ \"" + rootModule + "/internal/apisvc/things\"\n",
		"internal/gatewaysvc/shared/shared.go":     "package shared\n\nimport _ \"" + rootModule + "/internal/keys\"\n",
		"internal/keys/keys.go":                    "package keys\n\nconst Q = \"SELECT id FROM api_things\"\n",
		"internal/keys/keys_test.go":               "package keys\n\nconst T = \"SELECT id FROM gw_rows\"\n",
		"internal/gatewaysvc/indirect/indirect.go": "package indirect\n\nimport _ \"" + rootModule + "/internal/a\"\n",
		"internal/a/a.go":                          "package a\n\nimport _ \"" + rootModule + "/internal/keys\"\n",
	}
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	violations, err := checkBoundaries(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range violations {
		got = append(got, v.dir+" -> "+v.service)
	}
	want := []string{
		"internal/gatewaysvc/imports -> api",
		"internal/gatewaysvc/indirect -> api",
		"internal/gatewaysvc/migrations -> api",
		"internal/gatewaysvc/reads -> api",
		"internal/gatewaysvc/shared -> api",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("violations\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
