// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/agentdir"
)

func templateYAML(name string) string {
	return "name: " + name + "\nharness: claude-code\nconfig:\n  model: claude-sonnet-5-5\n"
}

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		name = filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func writeTemplate(t *testing.T) string {
	return writeFiles(t, map[string]string{"paddock.yaml": templateYAML("repo-explainer")})
}

type sent struct {
	tree    agentdir.Tree
	message []string
}

func (s sent) paths() string {
	var out []string
	for _, f := range s.tree.Files() {
		out = append(out, f.Path)
	}
	return strings.Join(out, " ")
}

func sentTo(t *testing.T, r recorded) sent {
	t.Helper()
	_, params, err := mime.ParseMediaType(r.contentType)
	if err != nil {
		t.Fatalf("content type %q: %v", r.contentType, err)
	}
	form, err := multipart.NewReader(strings.NewReader(r.body), params["boundary"]).ReadForm(64 << 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(form.File) != 1 || len(form.File["bundle"]) != 1 {
		t.Fatalf("files %v", form.File)
	}
	f, err := form.File["bundle"][0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := agentdir.Unpack(data)
	if err != nil {
		t.Fatal(err)
	}
	return sent{tree, form.Value["message"]}
}

func TestTemplatesCreate(t *testing.T) {
	f := newFake(t)
	f.env(t)
	const route = "POST /v1/projects/prj_test/templates/repo-explainer/versions"
	f.on(route, 200, versionJSON)
	dir := writeFiles(t, map[string]string{
		"paddock.yaml":    templateYAML("repo-explainer") + "instructions: docs/agents.md\ninbox: { a: inbox/a.ts }\n",
		"docs/agents.md":  "Explain.\n",
		"inbox/a.ts":      "import { b } from \"./lib/b\";\nexport default () => b;\n",
		"inbox/lib/b.ts":  "export const b = 1;\n",
		"package.json":    "{}\n",
		"inbox/a.test.ts": "", "docs/notes.md": "", "README.md": "", "src/a.go": "", "src/b/c.go": "", "node_modules/x/index.js": "",
	})
	r := run(t, "templates", "create", dir, "--message", "Explains the tests too")
	want := "Left out, because paddock.yaml does not name them and no function imports them:\n  docs/notes.md\n  inbox/a.test.ts\n  src/ (2 files)\n"
	if r.code != 0 || r.stdout != "created repo-explainer@1 (5 files)\n" || r.stderr != want {
		t.Fatalf("create: %+v", r)
	}
	request := f.requests()[0]
	got := sentTo(t, request)
	if got.paths() != "docs/agents.md inbox/a.ts inbox/lib/b.ts package.json paddock.yaml" || len(got.message) != 1 || got.message[0] != "Explains the tests too" || request.auth != "Bearer cred_test" {
		t.Fatalf("sent %s with the message %q as %s", got.paths(), got.message, request.auth)
	}

	dir = writeTemplate(t)
	f.on(route, 200, strings.Replace(versionJSON, `"created":true`, `"created":false`, 1))
	if r := run(t, "templates", "create", dir); r.code != 0 || r.stdout != "unchanged: repo-explainer@1 has the same files\n" || r.stderr != "" || sentTo(t, f.requests()[1]).message != nil {
		t.Fatalf("unchanged: %+v", r)
	}
	if r := run(t, "templates", "create", dir, "--message", "x"); r.code != 0 || r.stdout != "unchanged: repo-explainer@1 has the same files, and keeps the message it has\n" {
		t.Fatalf("unchanged with a message: %+v", r)
	}
	if r := run(t, "templates", "create", dir, "--secret", "TOKEN=x"); r.code != 2 || !strings.Contains(r.stderr, "unknown flag --secret") {
		t.Fatalf("--secret: %+v", r)
	}
	r = run(t, "templates", "create", dir, "--json")
	var v map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &v) != nil || v["created"] != false {
		t.Fatalf("json: %+v", r)
	}
}

func TestTemplatesCreateReportsProblemsLocally(t *testing.T) {
	f := newFake(t)
	f.env(t)
	dir := writeFiles(t, map[string]string{"paddock.yaml": "name: x\nconfig:\n  colour: blue\ninbox:\n  a: inbox/a.ts\n  b: inbox/b.ts\n", "inbox/b.ts": "export const b = 1;\n"})
	r := run(t, "templates", "create", dir)
	want := "error: " + dir + ` is not a valid template:
  paddock.yaml has no field "config.colour". Fields: model, small_model, effort, speed, permission_mode, rules, env, mcp_servers, plugins, marketplaces, skills, ask_user_timeout
  paddock.yaml has no harness, which a template needs. Add harness: claude-code, or codex, pi or native.
  paddock.yaml names inbox/a.ts as inbox.a, and the template does not have that file. Add it, or correct the path.
  inbox b: inbox/b.ts has no default export, so there is nothing to run. Write export default in front of the function.
`
	if r.code != 1 || r.stdout != "" || r.stderr != want {
		t.Fatalf("create: %+v\nwant %s", r, want)
	}
	empty := t.TempDir()
	if r := run(t, "templates", "create", empty); r.code != 1 || r.stderr != "error: "+empty+" has no paddock.yaml; paddock init "+empty+" writes one\n" {
		t.Fatalf("no paddock.yaml: %+v", r)
	}
	if len(f.requests()) != 0 {
		t.Fatalf("requests = %+v", f.requests())
	}
}

func TestLeftOutIsShort(t *testing.T) {
	var left []string
	for i := range 30 {
		left = append(left, fmt.Sprintf("%02d.md", i))
	}
	got := leftOut(agentdir.Map(nil), left)
	if len(got) != maxLeftOut+1 || got[0] != "00.md" || got[maxLeftOut] != "and 10 more" {
		t.Errorf("%v", got)
	}
}

func TestTheExamplesAreWholeTemplates(t *testing.T) {
	for _, dir := range []string{"../../examples/basic", "../../examples/hello", "../../examples/quickstart/server/agent"} {
		var said bytes.Buffer
		if _, err := (&app{stderr: &said}).packTemplate(dir, dir); err != nil || said.Len() > 0 {
			t.Errorf("%s: %v\n%s", dir, err, said.String())
		}
	}
}
