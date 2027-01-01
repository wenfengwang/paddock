// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	agentsdkModule   = "go.paddockai.dev/agentsdk"
	harnessModule    = "go.paddockai.dev/harness"
	nativeAdapterDir = "agentsdk/internal/nativeadapter"
)

func TestAgentsdkImportBoundary(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata" || name == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		allowAgentsdk := strings.HasPrefix(rel, "agentsdk/") || strings.HasPrefix(rel, "internal/daemon/")
		inHarness := strings.HasPrefix(rel, "harness/")
		core := strings.HasPrefix(rel, "harness/core/")
		adapter := isNativeAdapterSource(rel)
		mode := parser.ImportsOnly
		if adapter {
			mode = 0
		}
		file, err := parser.ParseFile(fset, path, nil, mode)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			switch {
			case inHarness && forbiddenHarnessImport(p, core):
				t.Errorf("%s:%d imports %s: harness is standard-library only; host I/O belongs outside the core", rel, fset.Position(imp.Pos()).Line, p)
			case forbiddenHarnessBypass(rel, p):
				t.Errorf("%s:%d imports %s: only %s may import the harness protocol outside the module", rel, fset.Position(imp.Pos()).Line, p, nativeAdapterDir)
			case adapter && isHarnessPackage(p) && forbiddenAdapterUse(file, imp, p):
				t.Errorf("%s:%d imports %s: nativeadapter must use the process protocol, not run the harness or compute its context policy", rel, fset.Position(imp.Pos()).Line, p)
			case !allowAgentsdk && forbiddenAgentsdkImport(p):
				t.Errorf("%s:%d imports %s: outside agentsdk/ and internal/daemon/, only %s/types and %s/proto may be imported", rel, fset.Position(imp.Pos()).Line, p, agentsdkModule, agentsdkModule)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func forbiddenAgentsdkImport(p string) bool {
	within := func(dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }
	return within(agentsdkModule) && !within(agentsdkModule+"/types") && !within(agentsdkModule+"/proto")
}

func isHarnessPackage(p string) bool {
	return p == harnessModule || strings.HasPrefix(p, harnessModule+"/")
}

func isNativeAdapterSource(rel string) bool {
	return path.Dir(rel) == nativeAdapterDir && !strings.HasSuffix(rel, "_test.go")
}

func forbiddenHarnessBypass(rel, p string) bool {
	if !isHarnessPackage(p) || strings.HasPrefix(rel, "harness/") || strings.HasSuffix(rel, "_test.go") {
		return false
	}
	return !isNativeAdapterSource(rel) || (p != harnessModule && p != harnessModule+"/core" && p != harnessModule+"/mcp")
}

func forbiddenAdapterUse(file *ast.File, imp *ast.ImportSpec, p string) bool {
	name := path.Base(p)
	if imp.Name != nil {
		name = imp.Name.Name
	}
	if name == "." || name == "_" {
		return true
	}
	for n := range ast.Preorder(file) {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Name != name || id.Obj != nil {
			continue
		}
		switch sel.Sel.Name {
		case "Open", "Inspect", "ModelContext", "Session", "Client":
			return true
		}
	}
	return false
}

func forbiddenHarnessImport(p string, core bool) bool {
	if isHarnessPackage(p) {
		return core && p != harnessModule+"/core"
	}
	pkg, err := build.Import(p, "", build.FindOnly|build.IgnoreVendor)
	if err != nil || !pkg.Goroot {
		return true
	}
	first, _, _ := strings.Cut(p, "/")
	switch first {
	case "os", "net", "syscall", "plugin":
		return core
	}
	return core && (p == "io/ioutil" || p == "path/filepath")
}

func TestForbiddenHarnessBypass(t *testing.T) {
	for rel, want := range map[string]bool{
		"internal/daemon/session.go":                      true,
		"cmd/paddockd/main.go":                            true,
		"agentsdk/harnesses/harnesses.go":                 true,
		"agentsdk/internal/codexadapter/adapter.go":       true,
		"agentsdk/internal/nativeadapterx/service.go":     true,
		"agentsdk/internal/nativeadapter/other/client.go": true,
		"agentsdk/internal/nativeadapter/native.go":       false,
		"harness/local/tools.go":                          false,
		"internal/daemon/session_test.go":                 false,
	} {
		for _, p := range []string{harnessModule, harnessModule + "/core", harnessModule + "/mcp"} {
			if got := forbiddenHarnessBypass(rel, p); got != want {
				t.Errorf("forbiddenHarnessBypass(%q, %q) = %v, want %v", rel, p, got, want)
			}
		}
	}
	for _, pkg := range []string{"local", "filestore", "responses", "core/private"} {
		if !forbiddenHarnessBypass("agentsdk/internal/nativeadapter/native.go", harnessModule+"/"+pkg) {
			t.Errorf("nativeadapter must not import harness/%s", pkg)
		}
	}
}

func TestNativeAdapterProtocol(t *testing.T) {
	for _, tc := range []struct {
		pkg, alias, use string
		forbidden       bool
	}{
		{"", "", "harness.Serve", false},
		{"/core", "", "core.Event{}", false},
		{"/mcp", "", "mcp.Server{}", false},
		{"", "", "harness.Open", true},
		{"/core", "", "core.Open()", true},
		{"/core", "engine", "engine.Open", true},
		{"/core", ".", "Open()", true},
		{"/core", "", "core.Inspect", true},
		{"/core", "", "core.ModelContext", true},
		{"/mcp", "", "mcp.Open", true},
	} {
		p := harnessModule + tc.pkg
		src := "package nativeadapter\nimport " + tc.alias + " " + strconv.Quote(p) + "\nvar _ = " + tc.use
		file, err := parser.ParseFile(token.NewFileSet(), "adapter.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := forbiddenAdapterUse(file, file.Imports[0], p); got != tc.forbidden {
			t.Errorf("%s forbidden = %v, want %v", tc.use, got, tc.forbidden)
		}
	}
}

func TestForbiddenHarnessImport(t *testing.T) {
	for _, p := range []string{agentsdkModule + "/types", rootModule + "/internal/daemon", "example.org/sdk", "other/client", "C"} {
		if !forbiddenHarnessImport(p, true) || !forbiddenHarnessImport(p, false) {
			t.Errorf("harness must not depend on %s", p)
		}
	}
	for _, p := range []string{"os", "os/exec", "syscall", "net", "net/http", "io/ioutil", "path/filepath", harnessModule, harnessModule + "/local", harnessModule + "/mcp"} {
		if !forbiddenHarnessImport(p, true) || forbiddenHarnessImport(p, false) {
			t.Errorf("%s belongs outside the harness core", p)
		}
	}
	for _, p := range []string{"encoding/json", "io/fs"} {
		if forbiddenHarnessImport(p, true) {
			t.Errorf("the core can use %s", p)
		}
	}
}

func TestForbiddenAgentsdkImport(t *testing.T) {
	for p, want := range map[string]bool{
		agentsdkModule:                            true,
		agentsdkModule + "/adapter":               true,
		agentsdkModule + "/internal/core":         true,
		agentsdkModule + "/protobuf":              true,
		agentsdkModule + "/types":                 false,
		agentsdkModule + "/proto/paddock":         false,
		agentsdkModule + "/proto/paddock/core/v1": false,
		agentsdkModule + "x":                      false,
		"go.paddockai.dev/paddock":                false,
		"github.com/wenfengwang/paddock":          false,
	} {
		if got := forbiddenAgentsdkImport(p); got != want {
			t.Errorf("forbiddenAgentsdkImport(%q) = %v, want %v", p, got, want)
		}
	}
}
