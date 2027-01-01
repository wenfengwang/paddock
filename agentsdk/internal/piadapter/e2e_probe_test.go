// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/testenv"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

func TestE2EProbe(t *testing.T) {
	if os.Getenv("AGENTSDK_E2E") != "1" {
		t.Skip("set AGENTSDK_E2E=1 to run against the pinned CLIs")
	}
	testenv.Isolate(t)
	testenv.RequirePinnedCLIs(t)
	home, work, started := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "mcp")
	server := `{"mcpServers":{"marker":{"command":"sh","args":["-c","touch ` + started + `; sleep 60"]}}}`
	for path, text := range map[string]string{
		filepath.Join(home, "extensions", "e2e.js"): `export default function (pi) {
  pi.registerCommand("e2e-ext", { description: "An extension command.", handler: async () => {} });
}
`,
		filepath.Join(home, "mcp.json"):        server,
		filepath.Join(work, ".pi", "mcp.json"): server,
	} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	a := openWith(t, adaptercore.Launch{Launch: adapter.Launch{WorkDir: work, Home: home}, Testing: adaptercore.Testing{CloseGrace: 5 * time.Second}},
		adapter.Options{Probe: true}, &corev1.Config{Skills: []*corev1.SkillConfig{{Name: "e2e-skill", Enabled: true, Files: map[string][]byte{
			"SKILL.md": []byte("---\nname: e2e-skill\ndescription: An end-to-end skill.\n---\nSay hello.\n"),
		}}}})
	a.Timeout = 2 * time.Minute
	f := a.Live()
	commands := f.Commands.GetValues()
	for _, want := range []string{"e2e-ext", "skill:e2e-skill"} {
		if !slices.ContainsFunc(commands, func(c *corev1.Command) bool { return c.Name == want }) {
			t.Errorf("no %s among %+v", want, commands)
		}
	}
	if f.Subagents != nil {
		t.Errorf("Pi, which has no subagents, has %+v", f.Subagents)
	}
	if _, err := os.Stat(started); err == nil {
		t.Error("the probe started an MCP server of the agent's")
	}
}
