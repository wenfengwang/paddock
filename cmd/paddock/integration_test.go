// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/paddock"
)

func integrationEnv(t *testing.T) (base, key, project string) {
	t.Helper()
	base, key, project = os.Getenv("PADDOCK_INTEGRATION_URL"), os.Getenv("PADDOCK_INTEGRATION_CREDENTIAL"), os.Getenv("PADDOCK_INTEGRATION_PROJECT")
	if base == "" || key == "" || project == "" {
		t.Skip("set PADDOCK_INTEGRATION_URL, PADDOCK_INTEGRATION_CREDENTIAL and PADDOCK_INTEGRATION_PROJECT, as scripts/sdk-integration.sh does")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PADDOCK_CREDENTIAL", key)
	t.Setenv("PADDOCK_BASE_URL", base)
	t.Setenv("PADDOCK_PROJECT", project)
	return base, key, project
}

func runJSON(t *testing.T, v any, args ...string) {
	t.Helper()
	r := run(t, append(args, "--json")...)
	if r.code != 0 {
		t.Fatalf("paddock %s: %+v", strings.Join(args, " "), r)
	}
	if err := json.Unmarshal([]byte(r.stdout), v); err != nil {
		t.Fatalf("paddock %s: %v\n%s", strings.Join(args, " "), err, r.stdout)
	}
}

func TestIntegrationCLI(t *testing.T) {
	integrationEnv(t)
	name := "cli-" + strings.ToLower(paddock.NewAgentID()[20:])
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "paddock.yaml"), []byte(templateYAML(name)), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, "templates", "create", dir, "--message", "The first version"); r.code != 0 || !strings.Contains(r.stdout, name+"@1") {
		t.Fatalf("templates create: %+v", r)
	}
	var template readTemplate
	if runJSON(t, &template, "templates", "get", name); *template.Version.Message != "The first version" || template.Files[0].Path != "paddock.yaml" {
		t.Fatalf("template %+v", template)
	}

	var agent paddock.Agent
	runJSON(t, &agent, "agents", "create", "--template", name, "--metadata", "suite=cli")
	t.Cleanup(func() { run(t, "agents", "delete", agent.ID) })
	if agent.Template == nil || agent.Template.Name != name || agent.Template.Version != 1 || agent.Metadata["suite"] != "cli" {
		t.Fatalf("agent %+v", agent)
	}

	var created paddock.CreateSessionResult
	runJSON(t, &created, "sessions", "create", agent.ID, "--harness", "claude-code")
	var receipt paddock.SendReceipt
	runJSON(t, &receipt, "sessions", "send", created.Session.ID, "Fix the login bug")
	if !strings.HasPrefix(receipt.SessionID, "ses_") || !strings.HasPrefix(receipt.MessageID, "msg_") {
		t.Fatalf("send %+v", receipt)
	}
	shot := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(shot, []byte("\x89PNG not really"), 0o644); err != nil {
		t.Fatal(err)
	}
	var withFile paddock.SendReceipt
	runJSON(t, &withFile, "sessions", "send", created.Session.ID, "What is wrong here?", "--attach", shot)
	if r := run(t, "sessions", "attachment", created.Session.ID, withFile.MessageID, "shot.png"); r.code != 0 || r.stdout != "\x89PNG not really" {
		t.Fatalf("sessions attachment: %+v", r)
	}
	if r := run(t, "sessions", "attachment", created.Session.ID, withFile.MessageID, "other.png"); r.code != 1 || !strings.Contains(r.stderr, "not_found") {
		t.Fatalf("sessions attachment of a missing file: %+v", r)
	}
	if r := run(t, "sessions", "list", "--agent", agent.ID); r.code != 0 || !strings.Contains(r.stdout, receipt.SessionID) {
		t.Fatalf("sessions list: %+v", r)
	}
	if r := run(t, "events", "list", "--session", receipt.SessionID, "--types", "message.queued"); r.code != 0 || !strings.Contains(r.stdout, "Fix the login bug") {
		t.Fatalf("events: %+v", r)
	}

	id, err := paddock.MessageIDFrom("cli-first-" + agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	var first, again paddock.CreateSessionResult
	runJSON(t, &first, "sessions", "create", agent.ID, "--harness", "claude-code", "--external-id", "cli-view", "--message", "look", "--message-id", id, "--attach", shot)
	runJSON(t, &again, "sessions", "create", agent.ID, "--external-id", "cli-view", "--message", "look", "--message-id", id, "--attach", shot)
	if first.MessageID == nil || *first.MessageID != id || again.Created || again.Session.ID != first.Session.ID {
		t.Fatalf("create with an attachment %+v, again %+v", first, again)
	}
	var page paddock.TurnPage
	deadline := time.Now().Add(time.Minute)
	for len(page.Turns) == 0 || page.Turns[0].State == paddock.TurnStateRunning {
		if time.Now().After(deadline) {
			t.Fatalf("history %+v", page)
		}
		time.Sleep(100 * time.Millisecond)
		runJSON(t, &page, "sessions", "history", first.Session.ID)
	}
	var snap paddock.SessionSnapshot
	runJSON(t, &snap, "sessions", "snapshot", first.Session.ID, "--turns", "1")
	if len(snap.Turns) != 1 || snap.Turns[0].ID != page.Turns[0].ID || snap.Cursor == "" {
		t.Fatalf("snapshot %+v", snap)
	}
	if r := run(t, "sessions", "snapshot", first.Session.ID); r.code != 0 || !strings.Contains(r.stdout, "> look") || !strings.Contains(r.stdout, "+shot.png") {
		t.Fatalf("snapshot: %+v", r)
	}
	var got paddock.Session
	runJSON(t, &got, "sessions", "get", first.Session.ID)
	if got.ID != first.Session.ID || got.AgentID != agent.ID {
		t.Fatalf("get %+v", got)
	}

	if r := run(t, "exec", agent.ID, "--", "sh", "-c", "printf 'hello from the sandbox' >notes.txt"); r.code != 0 {
		t.Fatalf("exec write: %+v", r)
	}
	if r := run(t, "exec", agent.ID, "--", "cat", "notes.txt"); r.code != 0 || r.stdout != "hello from the sandbox" {
		t.Fatalf("exec read: %+v", r)
	}
	if r := run(t, "exec", agent.ID, "--", "sh", "-c", "exit 3"); r.code != 3 {
		t.Fatalf("exec exit: %+v", r)
	}
}

func TestIntegrationCLIAgentDirectory(t *testing.T) {
	integrationEnv(t)
	name := "cli-" + strings.ToLower(paddock.NewAgentID()[20:])
	publish := func(instructions string) {
		t.Helper()
		dir := writeFiles(t, map[string]string{"paddock.yaml": templateYAML(name) + "instructions: AGENTS.md\n", "AGENTS.md": instructions})
		if r := run(t, "templates", "create", dir); r.code != 0 {
			t.Fatalf("templates create: %+v", r)
		}
	}
	publish("Answer briefly.\n")
	var agent paddock.Agent
	runJSON(t, &agent, "agents", "create", "--template", name, "--self-edit", "false")
	t.Cleanup(func() { run(t, "agents", "delete", agent.ID) })
	if agent.SelfEdit || len(agent.Commit) != 40 {
		t.Fatalf("agent %+v", agent)
	}
	get := func() paddock.Agent {
		t.Helper()
		var a paddock.Agent
		runJSON(t, &a, "agents", "get", agent.ID)
		return a
	}

	publish("Answer at length.\n")
	if got := get(); got.Template == nil || *got.Template != (paddock.TemplateRef{Name: name, Version: 1, Latest: 2}) || got.Commit != agent.Commit {
		t.Fatalf("an agent whose template has a new version %+v", got)
	}
	if r := run(t, "agents", "get", agent.ID); r.code != 0 || !strings.Contains(r.stdout, name+"@1 (the latest is 2)") ||
		!strings.Contains(r.stdout, agent.Commit) || !regexp.MustCompile(`(?m)^self edit: +false$`).MatchString(r.stdout) {
		t.Fatalf("agents get: %+v", r)
	}

	var updated paddock.Agent
	if runJSON(t, &updated, "agents", "update", agent.ID, "--self-edit", "true"); !updated.SelfEdit || updated.Commit != agent.Commit {
		t.Fatalf("agents update --self-edit true %+v", updated)
	}
	var layers paddock.ConfigLayers
	runJSON(t, &layers, "config", "set", "model=claude-opus-5-5", "--agent", agent.ID)
	committed := get().Commit
	if layers.Agent.Model == nil || *layers.Agent.Model != "claude-opus-5-5" || committed == agent.Commit {
		t.Fatalf("a config change made no commit: %+v", layers)
	}
	if r := run(t, "config", "set", "model=claude-opus-5-5", "--agent", agent.ID); r.code != 0 || get().Commit != committed {
		t.Fatalf("the same config again made a commit: %+v", r)
	}
	if r := run(t, "config", "set", "model=no-such-model", "--agent", agent.ID); r.code != 1 || !strings.Contains(r.stderr, "no-such-model") || get().Commit != committed {
		t.Fatalf("a model the agent cannot use: %+v", r)
	}
}

func TestIntegrationProjects(t *testing.T) {
	base, key, project := integrationEnv(t)
	var listed []listedProject
	runJSON(t, &listed, "projects", "list")
	if len(listed) != 1 || listed[0].ID != project || listed[0].Default {
		t.Fatalf("projects list %+v", listed)
	}

	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PADDOCK_CREDENTIAL", "")
	t.Setenv("PADDOCK_BASE_URL", "")
	t.Setenv("PADDOCK_PROJECT", "")
	creds, err := json.Marshal(map[string]string{"credential": key, "baseUrl": base})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "paddock", "client", "credentials")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, creds, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := run(t, "agents", "list"); r.code != 1 || !strings.Contains(r.stderr, "paddock projects use") {
		t.Fatalf("agents list with no project: %+v", r)
	}
	if r := run(t, "projects", "use", "prj_01jd7b3kq2v8w5x0m4n6p9r3t1"); r.code != 1 || !strings.Contains(r.stderr, "does not reach") {
		t.Fatalf("projects use of another project: %+v", r)
	}
	if r := run(t, "projects", "use", project); r.code != 0 {
		t.Fatalf("projects use: %+v", r)
	}
	runJSON(t, &listed, "projects", "list")
	if len(listed) != 1 || !listed[0].Default {
		t.Fatalf("projects list after use %+v", listed)
	}
	if r := run(t, "agents", "list"); r.code != 0 {
		t.Fatalf("agents list in the default project: %+v", r)
	}
	if r := run(t, "agents", "list", "--project", "prj_01jd7b3kq2v8w5x0m4n6p9r3t1"); r.code != 1 || !strings.Contains(r.stderr, "forbidden") {
		t.Fatalf("agents list in another project: %+v", r)
	}
}

func TestIntegrationCLISandboxProviders(t *testing.T) {
	integrationEnv(t)
	name := "cli-" + strings.ToLower(paddock.NewAgentID()[20:])
	config := func(sp paddock.SandboxProvider) map[string]any {
		t.Helper()
		var c map[string]any
		if err := json.Unmarshal(sp.Config, &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	var sp paddock.SandboxProvider
	runJSON(t, &sp, "sandbox-providers", "create", "--kind", "e2b", "--name", name,
		"--config", `{"apiKey":"e2b_cli_integration_secret","image":"base"}`, "--idle-sleep", "900")
	t.Cleanup(func() { run(t, "sandbox-providers", "delete", sp.ID) })
	if c := config(sp); !strings.HasPrefix(sp.ID, "sbp_") || sp.Name != name || c["apiKey"] != nil || c["image"] != "base" || c["idleSleepSeconds"] != 900.0 {
		t.Fatalf("created %+v %s", sp, sp.Config)
	}
	var list []paddock.SandboxProvider
	runJSON(t, &list, "sandbox-providers", "list")
	if !slices.ContainsFunc(list, func(p paddock.SandboxProvider) bool { return p.ID == sp.ID }) {
		t.Fatalf("%s not listed: %+v", sp.ID, list)
	}
	var up paddock.SandboxProvider
	runJSON(t, &up, "sandbox-providers", "update", sp.ID, "--config", `{"image":"next"}`, "--idle-sleep", "300")
	if c := config(up); c["image"] != "next" || c["idleSleepSeconds"] != 300.0 || c["domain"] != "e2b.app" {
		t.Fatalf("updated %s", up.Config)
	}
	if r := run(t, "sandbox-providers", "delete", sp.ID); r.code != 0 {
		t.Fatalf("delete: %+v", r)
	}
	if r := run(t, "sandbox-providers", "get", sp.ID); r.code != 1 || !strings.Contains(r.stderr, "not_found") {
		t.Fatalf("get after delete: %+v", r)
	}
}
