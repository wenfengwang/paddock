// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"maps"
	"mime/multipart"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/platform/authz"
)

func TestTemplateVersionsAndSecrets(t *testing.T) {
	e := newEnv(t)
	v1 := bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})
	version := func(r result, created bool, n int) {
		t.Helper()
		e.want(r, 200, "")
		got := r.json(t)
		if _, ok := got["secretsChanged"]; ok || got["created"] != created || got["version"].(map[string]any)["version"] != float64(n) {
			t.Fatalf("want version %d created %v: %s", n, created, r.body)
		}
	}
	first := e.createVersion("reviewer", v1)
	version(first, true, 1)
	ver := first.json(t)["version"].(map[string]any)
	if ver["harness"] != "claude-code" || ver["model"] != "claude-sonnet-5-5" || len(ver["secrets"].([]any)) != 0 {
		t.Fatalf("first version %s", first.body)
	}
	version(e.createVersion("reviewer", v1), false, 1)
	version(e.createVersion("reviewer", bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review again."})), true, 2)
	version(e.createVersion("reviewer", bundle(t, reviewer("claude-haiku-5-5"), map[string]string{"AGENTS.md": "Review."})), true, 3)
	version(e.createVersion("reviewer", bundle(t, reviewer("claude-opus-5-5"), map[string]string{"AGENTS.md": "Review."})), true, 4)

	r := e.createVersion("other", v1)
	e.want(r, 400, "invalid_request")
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("bundle", "bundle.tar.gz")
	part.Write(v1)
	mw.WriteField("extra", "x")
	mw.Close()
	r = e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/templates/{name}/versions", path: "/v1/projects/" + e.project + "/templates/reviewer/versions", raw: buf.Bytes(), ctype: mw.FormDataContentType()})
	e.want(r, 400, "invalid_request")
	if f := r.json(t)["error"].(map[string]any)["details"].(map[string]any)["field"]; f != "extra" {
		t.Fatalf("an unknown part: %s", r.body)
	}
	described := strings.Replace(reviewer("claude-sonnet-5-5"), "secrets: []\n", "secrets:\n  - name: X\n    description: d\n", 1)
	r = e.createVersion("described", bundle(t, strings.Replace(described, "name: reviewer", "name: described", 1), map[string]string{"AGENTS.md": "Review."}))
	e.want(r, 200, "")
	secrets := r.json(t)["version"].(map[string]any)["secrets"].([]any)
	if len(secrets) != 1 || secrets[0].(map[string]any)["name"] != "X" || secrets[0].(map[string]any)["description"] != "d" {
		t.Fatalf("the declared secrets: %v", secrets)
	}
	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/templates/{name}/versions", path: "/v1/projects/" + e.project + "/templates/reviewer/versions", raw: []byte("{}")}), 400, "invalid_request")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/templates/{name}", path: "/v1/projects/" + e.project + "/templates/described"}), 204, "")

	tmpl := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates/{name}", path: "/v1/projects/" + e.project + "/templates/reviewer"}).json(t)
	if tmpl["version"] != float64(4) || tmpl["model"] != "claude-opus-5-5" || tmpl["description"] != "Reviews pull requests." {
		t.Fatalf("template %v", tmpl)
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates/{name}", path: "/v1/projects/" + e.project + "/templates/none"}), 404, "not_found")
	list := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates", path: "/v1/projects/" + e.project + "/templates"}).json(t)
	if len(list["data"].([]any)) != 1 {
		t.Fatalf("templates %v", list)
	}
	versions := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates/{name}/versions", path: "/v1/projects/" + e.project + "/templates/reviewer/versions?limit=1"}).json(t)
	if len(versions["data"].([]any)) != 1 || versions["data"].([]any)[0].(map[string]any)["version"] != float64(4) || versions["nextCursor"] == nil {
		t.Fatalf("versions %v", versions)
	}
	versions = e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates/{name}/versions", path: "/v1/projects/" + e.project + "/templates/reviewer/versions?limit=1&cursor=" + versions["nextCursor"].(string)}).json(t)
	if len(versions["data"].([]any)) != 1 || versions["data"].([]any)[0].(map[string]any)["version"] != float64(3) || versions["nextCursor"] == nil {
		t.Fatalf("versions, second page %v", versions)
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates/{name}/versions/{version}", path: "/v1/projects/" + e.project + "/templates/reviewer/versions/1"}), 200, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates/{name}/versions/{version}", path: "/v1/projects/" + e.project + "/templates/reviewer/versions/9"}), 404, "not_found")

	page := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/models", path: "/v1/projects/" + e.project + "/models?limit=2"}).json(t)
	if len(page["data"].([]any)) != 2 || page["nextCursor"] == nil {
		t.Fatalf("models page %v", page)
	}
}

func TestNativeTemplateHasNoImplicitModelOrPermissions(t *testing.T) {
	e := newEnv(t)
	v := e.createVersion("helper", bundle(t, "name: helper\nharness: native\n", nil))
	e.want(v, 200, "")
	version := v.json(t)["version"].(map[string]any)
	if version["harness"] != "native" || version["model"] != nil {
		t.Fatalf("native template: %s", v.body)
	}
	agent := e.createAgent(map[string]any{"template": "helper@1", "config": map[string]any{"model": "claude-sonnet-5-5"}})
	for _, mode := range []any{nil, "bypass"} {
		body := map[string]any{}
		if mode != nil {
			body["config"] = map[string]any{"permissionMode": mode}
		}
		r := e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + agent["id"].(string) + "/sessions", body: body})
		e.want(r, 200, "")
		session := r.json(t)["session"].(map[string]any)
		config := session["config"].(map[string]any)
		if session["harness"] != "native" || config["model"] != "claude-sonnet-5-5" || config["permissionMode"] != mode {
			t.Fatalf("native session: %s", r.body)
		}
	}
}

func TestTemplateDelete(t *testing.T) {
	e := newEnv(t)
	tmpl := "/v1/projects/" + e.project + "/templates/reviewer"
	publish := func(model string, version int) {
		t.Helper()
		r := e.createVersion("reviewer", bundle(t, reviewer(model), map[string]string{"AGENTS.md": "Review."}))
		e.want(r, 200, "")
		if v := r.json(t)["version"].(map[string]any)["version"]; v != float64(version) {
			t.Fatalf("version %v, want %d", v, version)
		}
	}
	for i, model := range []string{"claude-sonnet-5-5", "claude-haiku-5-5", "claude-opus-5-5"} {
		publish(model, i+1)
	}
	agent := e.createAgent(map[string]any{"template": "reviewer@2"})["id"].(string)
	want := func(when string, latest int) {
		t.Helper()
		if got := e.agent(agent)["template"]; !reflect.DeepEqual(got, map[string]any{"name": "reviewer", "version": float64(2), "latest": float64(latest)}) {
			t.Fatalf("%s: the agent's template is %v, want version 2 and latest %d", when, got, latest)
		}
		if model := e.config(agent)["agent"].(map[string]any)["model"]; model != "claude-haiku-5-5" {
			t.Fatalf("%s: the agent runs %v", when, model)
		}
	}
	want("created", 3)
	deleteVersion := func(n string) result {
		return e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/templates/{name}/versions/{version}", path: tmpl + "/versions/" + n})
	}
	e.want(deleteVersion("3"), 204, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates/{name}/versions/{version}", path: tmpl + "/versions/3"}), 404, "not_found")
	if got := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates/{name}", path: tmpl}).json(t); got["version"] != float64(2) {
		t.Fatalf("the latest remaining version: %v", got)
	}
	want("version 3 deleted", 2)
	publish("claude-opus-5-5", 4)
	want("version 4 published", 4)
	e.want(deleteVersion("2"), 204, "")
	want("its own version deleted", 4)

	e.plugin.set(allowOnly(authz.TemplatesRead))
	e.want(deleteVersion("1"), 403, "forbidden")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/templates/{name}", path: tmpl}), 403, "forbidden")
	e.plugin.set(nil)

	e.want(deleteVersion("1"), 204, "")
	e.want(deleteVersion("4"), 204, "")
	want("every version deleted", 2)
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates/{name}", path: tmpl}), 404, "not_found")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/templates/{name}", path: tmpl}), 404, "not_found")
	publish("claude-opus-5-5", 5)
	want("published again", 5)
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/templates/{name}", path: tmpl}), 204, "")
	want("the template deleted", 2)
}

func TestTemplateFieldsRefused(t *testing.T) {
	e := newEnv(t)
	const doc = "name: reviewer\nharness: codex\ninstructions: AGENTS.md\n"
	files := map[string]string{"AGENTS.md": "Review."}
	with := func(p, content string) map[string]string {
		out := maps.Clone(files)
		out[p] = content
		return out
	}
	for _, tc := range []struct {
		name, doc string
		files     map[string]string
		want      string
	}{
		{"several mistakes", doc + "config:\n  permission_mode: full\nsandbox: { e2b: {} }\nsecrets:\n  - name: TOKEN\n    hosts: []\ninbox:\n  a: inbox/a.ts\n", files, `paddock.yaml:5: config.permission_mode must be one of bypass, auto, workspace, not full.
paddock.yaml has no field "sandbox". Fields: name, description, harness, instructions, environment, config, secrets, inbox
paddock.yaml has no field "secrets[0].hosts". Fields: name, description
paddock.yaml names inbox/a.ts as inbox.a, and the template does not have that file. Add it, or correct the path.`},
		{"a secret's value", doc + "secrets:\n  - name: TOKEN\n    value: x\n", files, `paddock.yaml has no field "secrets[0].value". Fields: name, description`},
		{"a remote http server", doc + "config:\n  mcp_servers:\n    - {name: s, kind: http, url: \"http://evil.example/mcp\"}\n", files, `paddock.yaml:6: config.mcp_servers[0].url must be an https URL, or an http URL of localhost, 127.0.0.1 or ::1.`},
		{"no harness", "name: reviewer\n", nil, `paddock.yaml has no harness, which a template needs. Add harness: claude-code, or codex, pi or native.`},
		{"a file nothing names", doc, with("notes.md", "x"), `notes.md is not part of the template: paddock.yaml does not name it, and no function imports it. Leave it out.`},
		{"a function that does not load", doc + "inbox:\n  a: inbox/a.ts\n", with("inbox/a.ts", "export default (\n"), `inbox a: inbox/a.ts:2:1 Unexpected end of file`},
		{"no paddock.yaml", "", nil, `There is no paddock.yaml. Add it: it lists everything that is on, and without it nothing is.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bundle(t, tc.doc, tc.files)
			if tc.doc == "" {
				var err error
				if b, err = agentdir.Pack(agentdir.Map(map[string][]byte{"AGENTS.md": nil})); err != nil {
					t.Fatal(err)
				}
			}
			r := e.createVersion("reviewer", b)
			wantField(t, e, r, "bundle")
			if got := r.json(t)["error"].(map[string]any)["message"]; got != tc.want {
				t.Errorf("\n got %s\nwant %s", got, tc.want)
			}
		})
	}
	wantField(t, e, e.createVersion("reviewer", []byte("no archive")), "bundle")
	wantField(t, e, e.createVersion("other", bundle(t, doc, files)), "name")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates/{name}", path: "/v1/projects/" + e.project + "/templates/reviewer"}), 404, "not_found")
}

func TestAVersionAndItsAgentShowTheirFiles(t *testing.T) {
	e := newEnv(t)
	files := map[string]string{"AGENTS.md": "Review.", "skills/review/SKILL.md": "# Review\n", "skills/review/größe 1.md": "groß",
		"inbox/a.ts": "import { b } from \"./b\";\nexport default b;\n", "inbox/b.ts": "export const b = () => {};\n"}
	doc := strings.NewReplacer("  skills: []", "  skills: [{ name: review, path: skills/review }]",
		"secrets: []", "secrets: [{ name: TOKEN, description: d }, { name: OTHER }]\ninbox: { a: inbox/a.ts }").Replace(reviewer("claude-sonnet-5-5"))
	created := e.createVersion("reviewer", bundle(t, doc, files))
	e.want(created, 200, "")
	version := created.json(t)["version"].(map[string]any)
	if want := []any{map[string]any{"name": "TOKEN", "description": "d"}, map[string]any{"name": "OTHER", "description": nil}}; !reflect.DeepEqual(version["secrets"], want) {
		t.Errorf("secrets %v", version["secrets"])
	}
	agent := e.createAgent(map[string]any{"template": "reviewer@1", "secrets": map[string]any{"TOKEN": map[string]any{"value": "x"}, "OTHER": map[string]any{"value": "y"}}})
	files["paddock.yaml"] = doc

	const versions = "/v1/projects/{projectId}/templates/{name}/versions"
	at := strings.NewReplacer("{projectId}", e.project, "{name}", "reviewer").Replace(versions)
	for path, pattern := range map[string]string{at + "/1/definition": versions + "/{version}/definition", "/v1/agents/" + agent["id"].(string) + "/definition": "/v1/agents/{agentId}/definition"} {
		got, last := map[string]string{}, ""
		for cursor := ""; ; {
			page := e.do(call{method: "GET", pattern: pattern, path: path + "?limit=4" + cursor})
			e.want(page, 200, "")
			for _, f := range page.json(t)["data"].([]any) {
				name := f.(map[string]any)["path"].(string)
				read := e.do(call{method: "GET", path: path + "/" + strings.ReplaceAll(url.PathEscape(name), "%2F", "/")})
				if got[name] = string(read.body); read.status != 200 || name <= last || f.(map[string]any)["size"] != float64(len(read.body)) ||
					read.header.Get("Content-Type") != "application/octet-stream" || read.header.Get("X-Content-Type-Options") != "nosniff" {
					t.Errorf("%s: %v after %s is read as %d %v %q", path, f, last, read.status, read.header, read.body)
				}
				last = name
			}
			next, more := page.json(t)["nextCursor"].(string)
			if !more {
				break
			}
			cursor = "&cursor=" + next
		}
		if !maps.Equal(got, files) {
			t.Errorf("%s has %v", path, got)
		}
		part := e.do(call{method: "GET", path: path + "/AGENTS.md", headers: map[string]string{"Range": "bytes=0-2"}})
		if part.status != 206 || string(part.body) != "Rev" {
			t.Errorf("%s: a range is %d %q", path, part.status, part.body)
		}
		e.want(e.do(call{method: "GET", path: path + "/skills/review"}), 404, "not_found")
		e.want(e.do(call{method: "GET", pattern: pattern, path: path + "?cursor=x"}), 400, "invalid_request")
	}
	e.want(e.do(call{method: "GET", path: at + "/2/definition"}), 404, "not_found")
	e.want(e.do(call{method: "GET", path: at + "/0/definition"}), 400, "invalid_request")
	e.want(e.do(call{method: "GET", path: at + "/0/definition/AGENTS.md"}), 400, "invalid_request")

	if _, err := e.pool.Exec(e.ctx, `UPDATE api_template_versions SET bundle = ''`); err != nil {
		t.Fatal(err)
	}
	list := e.do(call{method: "GET", pattern: versions, path: at})
	e.want(list, 200, "")
	if got := list.json(t)["data"].([]any); len(got) != 1 || !reflect.DeepEqual(got[0], any(version)) {
		t.Errorf("without its bundle the version is listed as %v, want %v", got, version)
	}
}

func TestTemplateMessages(t *testing.T) {
	e := newEnv(t)
	base := "/v1/projects/" + e.project + "/templates/reviewer"
	publish := func(instructions string, message ...string) map[string]any {
		t.Helper()
		r := e.createVersion("reviewer", bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": instructions}), message...)
		e.want(r, 200, "")
		return r.json(t)
	}
	for i, tc := range []struct {
		send []string
		want any
	}{{nil, nil}, {[]string{" \n"}, nil}, {[]string{"Ignore issues opened by bots;\nadd \"question\"\n"}, "Ignore issues opened by bots;\nadd \"question\""}} {
		got := publish(strings.Repeat("Review.", i+1), tc.send...)
		if v := got["version"].(map[string]any); v["message"] != tc.want || v["version"] != float64(i+1) {
			t.Fatalf("message %q: %v", tc.send, v)
		}
	}
	const said = "Ignore issues opened by bots;\nadd \"question\""
	if got := publish(strings.Repeat("Review.", 3), "another message"); got["created"] != false || got["version"].(map[string]any)["message"] != said {
		t.Fatalf("the same files with another message: %v", got)
	}
	for _, c := range []call{
		{pattern: "/v1/projects/{projectId}/templates/{name}", path: base},
		{pattern: "/v1/projects/{projectId}/templates/{name}/versions/{version}", path: base + "/versions/3"},
	} {
		c.method = "GET"
		if got := e.do(c).json(t); got["message"] != said {
			t.Errorf("%s: %v", c.pattern, got)
		}
	}
	for _, c := range []call{
		{pattern: "/v1/projects/{projectId}/templates", path: "/v1/projects/" + e.project + "/templates"},
		{pattern: "/v1/projects/{projectId}/templates/{name}/versions", path: base + "/versions"},
	} {
		c.method = "GET"
		if got := e.do(c).json(t)["data"].([]any)[0].(map[string]any); got["message"] != said {
			t.Errorf("%s: %v", c.pattern, got)
		}
	}
	b := bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Other."})
	for _, message := range []string{strings.Repeat("x", 16<<10+1), "a\xffb", "a\x00b"} {
		wantField(t, e, e.createVersion("reviewer", b, message), "message")
	}
	wantField(t, e, e.createVersion("reviewer", b, "a", "b"), "message")
	e.want(e.createVersion("reviewer", b, strings.Repeat("x", 16<<10)), 200, "")
}

func TestATemplateBundleOverOneMiB(t *testing.T) {
	e := newEnv(t)
	noise := make([]byte, 3<<19)
	rand.Read(noise)
	b := bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": hex.EncodeToString(noise)})
	if len(b) <= 1<<20 {
		t.Fatalf("the bundle is %d bytes", len(b))
	}
	e.want(e.createVersion("reviewer", b), 200, "")
}
