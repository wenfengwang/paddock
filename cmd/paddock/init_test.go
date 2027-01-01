// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/agentdir"
)

func TestInit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "My Helper")
	r := run(t, "init", dir, "--harness", "codex")
	want := "wrote paddock.yaml\nwrote AGENTS.md\nwrote inbox/deploys.ts\nwrote inbox/weekly.ts\n\nNext:\n  paddock server start\n  paddock templates create --local " + dir + "\n"
	if r.code != 0 || r.stdout != want {
		t.Fatalf("init: %+v", r)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	const doc = `# Only what this file lists is on.
# Reference: https://docs.paddockai.dev/guides/agent-directory#paddock-yaml
name: my-helper
description: An agent that answers in its own workspace
harness: codex
instructions: AGENTS.md
inbox:
  deploys: inbox/deploys.ts
  weekly: inbox/weekly.ts
`
	if got := read("paddock.yaml"); got != doc {
		t.Errorf("paddock.yaml is\n%s", got)
	}
	for _, name := range []string{"inbox/deploys.ts", "inbox/weekly.ts"} {
		if code := read(name); !strings.Contains(code, "export default") || !strings.Contains(agentdir.Readme, "```ts\n// "+name+"\n"+code+"```\n") {
			t.Errorf("%s is not the README's:\n%s", name, code)
		}
	}
	if r := run(t, "init", dir); r.code != 1 || !strings.Contains(r.stderr, "paddock.yaml already exists") || read("paddock.yaml") != doc {
		t.Fatalf("a second init: %+v", r)
	}
}

func TestInitKeepsWhatIsThere(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Mine.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := run(t, "init", dir, "--name", "mine", "--minimal", "--json")
	var got struct{ Written, Kept []string }
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &got) != nil || strings.Join(got.Written, " ") != "paddock.yaml" || strings.Join(got.Kept, " ") != "AGENTS.md" {
		t.Fatalf("init: %+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "AGENTS.md")); string(b) != "Mine.\n" {
		t.Fatalf("AGENTS.md is %q", b)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "paddock.yaml"))
	if strings.Contains(string(b), "inbox") {
		t.Fatalf("paddock.yaml is\n%s", b)
	}
}

func TestInitRefusesWhatNoTemplateHas(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"a harness":   {[]string{"--harness", "gemini"}, "error: harness must be one of claude-code, codex, pi, native, not gemini.\n"},
		"a name":      {[]string{"--name", "Bad_Name"}, "error: name is Bad_Name, but a name is 1 to 64 of a-z, 0-9 and \"-\", and neither starts nor ends with \"-\".\n"},
		"a long text": {[]string{"--description", strings.Repeat("a", 1001)}, "error: description has 1,001 characters, more than 1,000.\n"},
		"two lines":   {[]string{"--description", "line one\nline two"}, "error: --description must be one non-blank line\n"},
		"no text":     {[]string{"--description", "   "}, "error: --description must be one non-blank line\n"},
	} {
		dir := filepath.Join(t.TempDir(), "helper")
		if r := run(t, append([]string{"init", dir}, tc.args...)...); r.code != 1 || r.stderr != tc.want {
			t.Errorf("%s: %+v", name, r)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s: %s was written: %v", name, dir, err)
		}
	}
}

func TestInitThenCreate(t *testing.T) {
	f := newFake(t)
	f.env(t)
	dir := filepath.Join(t.TempDir(), "helper")
	const description = "Answers: what's #1?"
	if r := run(t, "init", dir, "--description", description); r.code != 0 {
		t.Fatalf("init: %+v", r)
	}
	f.on("POST /v1/projects/prj_test/templates/helper/versions", 200, versionJSON)
	r := run(t, "templates", "create", dir)
	if r.code != 0 || r.stderr != "" || !strings.Contains(r.stdout, "(4 files)") {
		t.Fatalf("create: %+v", r)
	}
	d, problems, err := agentdir.Read(sentTo(t, f.requests()[0]).tree)
	if err != nil || len(problems) > 0 || d.Description != description {
		t.Fatalf("sent %+v: %v %v", d, problems, err)
	}
}
