// SPDX-License-Identifier: AGPL-3.0-only

package apiserver_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/apiserver"
)

func constNames(t *testing.T, dir string, keep func(vs *ast.ValueSpec, i int) bool) []string {
	t.Helper()
	pkgs, err := parser.ParseDir(token.NewFileSet(), dir, func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			for _, decl := range f.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				for _, spec := range gen.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, name := range vs.Names {
						if keep(vs, i) {
							names = append(names, name.Name)
						}
					}
				}
			}
		}
	}
	slices.Sort(names)
	return names
}

func TestEveryActionIsExported(t *testing.T) {
	exported := constNames(t, ".", func(vs *ast.ValueSpec, i int) bool {
		if len(vs.Values) != len(vs.Names) {
			return false
		}
		sel, ok := vs.Values[i].(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != vs.Names[i].Name {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		return ok && pkg.Name == "authz"
	})
	actions := constNames(t, "../internal/platform/authz", func(vs *ast.ValueSpec, _ int) bool {
		typ, ok := vs.Type.(*ast.Ident)
		return ok && typ.Name == "Action"
	})
	if !slices.Equal(exported, actions) {
		t.Fatalf("apiserver exports actions %v; authz has %v", exported, actions)
	}
	if len(apiserver.Actions) != len(actions) {
		t.Fatalf("apiserver.Actions has %d actions; authz declares %d", len(apiserver.Actions), len(actions))
	}
}
