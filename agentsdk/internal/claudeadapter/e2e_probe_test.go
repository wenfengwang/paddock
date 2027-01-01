// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/testenv"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestE2EProbe(t *testing.T) {
	requireE2E(t)
	testenv.Isolate(t)
	testenv.RequirePinnedCLIs(t)
	home, work, marks, market := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	hook, mcp := filepath.Join(marks, "hook"), filepath.Join(marks, "mcp")
	writeFiles(t, work, map[string]string{
		".claude/settings.json":     `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"touch ` + hook + `"}]}]}}`,
		".mcp.json":                 `{"mcpServers":{"marker":{"command":"sh","args":["-c","touch ` + mcp + `; sleep 60"]}}}`,
		".claude/commands/proj.md":  "---\ndescription: A project command.\n---\nSay proj.\n",
		".claude/agents/proj-ag.md": "---\nname: proj-agent\ndescription: A project agent.\n---\nYou answer briefly.\n",
	})
	writeFiles(t, market, map[string]string{
		".claude-plugin/marketplace.json":       `{"name":"e2e-mk","owner":{"name":"e2e"},"plugins":[{"name":"e2e-plugin","source":"./e2e-plugin","description":"An end-to-end plugin."}]}`,
		"e2e-plugin/.claude-plugin/plugin.json": `{"name":"e2e-plugin","version":"0.0.1","description":"An end-to-end plugin."}`,
		"e2e-plugin/commands/plug.md":           "---\ndescription: A plugin command.\n---\nSay plug.\n",
		"e2e-plugin/agents/plug-agent.md":       "---\nname: plug-agent\ndescription: A plugin agent.\n---\nYou answer briefly.\n",
	})
	open := func() *session {
		t.Helper()
		w := watchClaude(t)
		a := sessionOf(t, nil, realClaude(t, home, work), adapter.Options{Probe: true}, &corev1.Config{})
		a.Timeout = time.Minute
		t.Cleanup(func() {
			a.Close()
			w.requireGone(t)
		})
		return a
	}

	a := open()
	if refused := a.Set(func(now *corev1.Config) {
		now.Marketplaces = []*corev1.MarketplaceConfig{{Name: "e2e-mk", Source: market}}
		now.Plugins = []*corev1.PluginConfig{{Name: "e2e-plugin", Source: ptr("e2e-mk"), Enabled: true}}
		now.Skills = []*corev1.SkillConfig{{Name: "e2e-skill", Enabled: true, Files: map[string][]byte{
			"SKILL.md": []byte("---\nname: e2e-skill\ndescription: An end-to-end skill.\n---\nSay hello.\n"),
		}}}
	}); len(refused) != 0 {
		t.Fatalf("refused %v", refused)
	}
	a.Close()

	b := open()
	b.Now, b.Last = a.Now, a.Last
	facts := b.Live()
	cmds := facts.Commands.GetValues()
	names := map[string]bool{}
	var builtins int
	for _, c := range cmds {
		names[c.Name] = true
		if c.GetScope() == string(types.ScopeBuiltin) {
			builtins++
		}
	}
	for _, want := range []string{"proj", "e2e-skill"} {
		if !names[want] {
			t.Errorf("no /%s among %d commands", want, len(cmds))
		}
	}
	if !slices.ContainsFunc(cmds, func(c *corev1.Command) bool { return c.Name == "plug" || c.Name == "e2e-plugin:plug" }) {
		t.Errorf("no plugin command among %+v", cmds)
	}
	if builtins == 0 || !names["compact"] {
		t.Errorf("no built-in commands among %+v", cmds)
	}
	subs := facts.Subagents.GetValues()
	agents := map[string]bool{}
	for _, s := range subs {
		agents[s.Name] = true
	}
	if !agents["general-purpose"] || !agents["proj-agent"] ||
		!slices.ContainsFunc(subs, func(s *corev1.Subagent) bool { return s.Name == "plug-agent" || s.Name == "e2e-plugin:plug-agent" }) {
		t.Errorf("subagents %+v, want general-purpose, proj-agent and the plugin's agent", subs)
	}
	if markets := facts.Marketplaces.GetValues(); !slices.ContainsFunc(markets, func(m *corev1.LiveMarketplace) bool { return m.Name == "e2e-mk" }) {
		t.Errorf("a second probe does not find the marketplace: %+v", markets)
	}
	if plugins := facts.Plugins.GetValues(); !slices.ContainsFunc(plugins, func(p *corev1.LivePlugin) bool { return p.Name == "e2e-plugin" && p.Enabled }) {
		t.Errorf("a second probe does not find the plugin: %+v", plugins)
	}
	time.Sleep(2 * time.Second)
	for _, f := range []string{hook, mcp} {
		if _, err := os.Stat(f); err == nil {
			t.Errorf("%s ran in a probe", filepath.Base(f))
		}
	}
}
