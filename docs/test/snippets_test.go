// SPDX-License-Identifier: AGPL-3.0-only

// Package docstest type-checks the Go code samples of the documentation site
// against package paddock, so a sample that names a method, field, or type the
// SDK does not have fails go test ./... (docs/AGENTS.md).
package docstest

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// snippet is one fenced code block of a page.
type snippet struct {
	file string // relative to docs/
	line int    // the first line of the code, 1-based
	lang string
	code string
}

var fenceOpen = regexp.MustCompile("^(\\s*)```(\\w+)")

// extract returns every fenced block of lang in the pages under dir.
func extract(t *testing.T, dir, lang string) []snippet {
	t.Helper()
	var out []snippet
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path != dir && (d.Name() == "test" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) {
			return filepath.SkipDir
		}
		if d.IsDir() || filepath.Ext(path) != ".mdx" {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open %s: %w", path, err)
		}
		defer f.Close()
		rel, _ := filepath.Rel(dir, path)
		sc := bufio.NewScanner(f)
		var cur *snippet
		var indent string
		var body []string
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			if cur == nil {
				if m := fenceOpen.FindStringSubmatch(line); m != nil {
					cur = &snippet{file: rel, line: n + 1, lang: m[2]}
					indent, body = m[1], nil
				}
				continue
			}
			if strings.TrimSpace(line) == "```" {
				if cur.lang == lang {
					cur.code = strings.Join(body, "\n") + "\n"
					out = append(out, *cur)
				}
				cur = nil
				continue
			}
			body = append(body, strings.TrimPrefix(line, indent))
		}
		return sc.Err()
	})
	if err != nil {
		t.Fatalf("read pages: %v", err)
	}
	return out
}

// prelude declares what a fragment may use without declaring it, as the
// guides assume: a client, an agent, a session.
const prelude = `package snippet

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"go.paddockai.dev/paddock"
)

var (
	_ = errors.New
	_ = fmt.Sprint
	_ = log.Print
	_ = os.Getenv
	_ = time.Second
)

var (
	ctx       = context.Background()
	client    *paddock.Client
	agent     *paddock.Agent
	session   *paddock.Session
)
`

func complete(file string) bool {
	return !strings.HasPrefix(filepath.ToSlash(file), "examples/")
}

var importLine = regexp.MustCompile(`^import\s+(\w+\s+)?"[^"]+"\s*$`)

// source turns a snippet into a Go file and the number of lines placed before
// the snippet's first line.
func source(s snippet) (string, int) {
	if strings.HasPrefix(s.code, "package ") {
		return s.code, 0
	}
	var lines []string
	for _, l := range strings.Split(s.code, "\n") {
		if importLine.MatchString(l) {
			l = "" // the prelude imports what the samples use; keep the line numbers
		}
		lines = append(lines, l)
	}
	code := strings.Join(lines, "\n")
	head := prelude
	if strings.HasPrefix(strings.TrimSpace(code), "func ") || strings.HasPrefix(strings.TrimSpace(code), "type ") {
		return head + code, strings.Count(head, "\n")
	}
	head += "\nfunc snippet() error {\n"
	return head + code + "\nreturn nil\n}\n", strings.Count(head, "\n")
}

func TestGoSnippets(t *testing.T) {
	snippets := extract(t, "..", "go")
	if len(snippets) < 20 {
		t.Fatalf("found %d Go samples; the extractor is broken", len(snippets))
	}
	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "source", nil)
	for _, s := range snippets {
		name := fmt.Sprintf("%s:%d", s.file, s.line)
		if complete(s.file) && (!strings.HasPrefix(s.code, "package main\n") || !strings.Contains(s.code, "\nfunc main() {")) {
			t.Errorf("%s: a sample on this page is a complete program: package main, its imports, and func main", name)
			continue
		}
		code, offset := source(s)
		f, err := parser.ParseFile(fset, name, code, parser.SkipObjectResolution)
		if err != nil {
			t.Errorf("%s: parse: %v\n%s", name, err, code)
			continue
		}
		var errs []string
		conf := types.Config{
			Importer: imp,
			Error: func(err error) {
				te, ok := err.(types.Error)
				if ok && te.Soft && (strings.Contains(te.Msg, "declared and not used") || strings.Contains(te.Msg, "imported and not used")) {
					return // a sample shows a value without using it
				}
				if ok {
					pos := te.Fset.Position(te.Pos)
					errs = append(errs, fmt.Sprintf("%s:%d: %s", s.file, s.line+pos.Line-1-offset, te.Msg))
					return
				}
				errs = append(errs, err.Error())
			},
		}
		_, _ = conf.Check("snippet", fset, []*ast.File{f}, nil)
		for _, e := range errs {
			t.Error(e)
		}
	}
	t.Logf("type-checked %d Go samples", len(snippets))
}
