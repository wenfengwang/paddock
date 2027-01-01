// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"slices"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
)

func saying(t *testing.T, document string) *directory.Version {
	t.Helper()
	d, problems, err := agentdir.Read(agentdir.Map(map[string][]byte{agentdir.FileName: []byte(document)}))
	if err != nil || len(problems) > 0 {
		t.Fatalf("read\n%s\n%v %v", document, problems, err)
	}
	return &directory.Version{Definition: d.Definition}
}

func TestLines(t *testing.T) {
	const docs = "config:\n  mcp_servers:\n    - name: docs\n      kind: http\n      url: https://mcp.example.com\n"
	const release = "config:\n  skills:\n    - name: release\n      path: skills/release\n"
	for _, c := range []struct {
		name    string
		was, is string
		touched func(*difference)
		own     string
		want    []string
	}{
		{name: "nothing", was: "harness: codex\n" + docs, is: "harness: codex\n" + docs},
		{name: "what only describes", was: "name: a\ndescription: b\n", is: "name: c\ndescription: d\n"},
		{name: "the instructions' text", was: "instructions: AGENTS.md\n", is: "instructions: AGENTS.md\n", touched: func(d *difference) { d.is.Digests = map[string]string{"AGENTS.md": "other"} },
			want: []string{"AGENTS.md: every conversation reads it from its next turn. One that runs something in the background reads it once that has ended"}},
		{name: "other instructions", was: "instructions: AGENTS.md\n", is: "instructions: prompt.md\n",
			want: []string{"prompt.md: every conversation reads it from its next turn. One that runs something in the background reads it once that has ended"}},
		{name: "no instructions", was: "instructions: AGENTS.md\n",
			want: []string{"instructions: no conversation reads AGENTS.md from its next turn"}},
		{name: "fields", is: "config:\n  model: a\n  small_model: b\n  effort: high\n  speed: fast\n  permission_mode: bypass\n  ask_user_timeout: 90\n",
			want: []string{
				"model: every conversation uses a from its next turn",
				"small_model: every conversation uses b from its next turn",
				"effort: every conversation uses high from its next turn",
				"speed: every conversation uses fast from its next turn",
				"permission_mode: every conversation uses bypass from its next turn",
				"ask_user_timeout: every conversation uses 90 seconds from its next turn",
			}},
		{name: "fields the conversation has itself", was: "config:\n  model: a\n  ask_user_timeout: 60\n", is: "config:\n  ask_user_timeout: 90\n", own: `{"model": "c", "askUserTimeout": 30, "effort": "low"}`,
			want: []string{
				"model: every conversation uses the default from its next turn. This conversation keeps c, set for it alone",
				"ask_user_timeout: every conversation uses 90 seconds from its next turn. This conversation keeps 30 seconds, set for it alone",
			}},
		{name: "rules", was: "config:\n  rules:\n    allow: [Read]\n", is: "config:\n  rules:\n    deny: [Bash]\n", own: `{"rules": {"allow": ["Edit"]}}`,
			want: []string{"rules: every conversation uses them from its next turn. This conversation keeps its own, set for it alone"}},
		{name: "no rules", was: "config:\n  rules:\n    allow: [Read]\n",
			want: []string{"rules: no conversation has any from its next turn"}},
		{name: "env", was: "config:\n  env:\n    A: a\n    B: b\n    C: c\n", is: "config:\n  env:\n    A: a\n    B: x\n    D: d\n", own: `{"env": {"B": "mine"}}`,
			want: []string{
				"env B: every conversation has it from its next turn. This conversation keeps its own, set for it alone",
				"env C: no conversation has it from its next turn",
				"env D: every conversation has it from its next turn",
			}},
		{name: "an entry", is: docs, want: []string{"mcp_servers docs: every conversation has it from its next turn"}},
		{name: "an entry gone", was: docs, own: `{"mcpServers": [{"name": "docs", "enabled": true}]}`, want: []string{"mcp_servers docs: no conversation has it from its next turn"}},
		{name: "an entry the conversation has itself", was: docs, is: strings.Replace(docs, "mcp.", "docs.", 1), own: `{"mcpServers": [{"name": "docs", "kind": "stdio", "command": "x"}]}`,
			want: []string{"mcp_servers docs: every conversation has it from its next turn. This conversation keeps its own, set for it alone"}},
		{name: "an entry turned off", was: docs, is: docs + "      enabled: false\n", own: `{"mcpServers": [{"name": "docs", "enabled": true}]}`,
			want: []string{"mcp_servers docs: no conversation has it from its next turn. This conversation keeps it on, set for it alone"}},
		{name: "an entry the conversation turned off", is: docs, own: `{"mcpServers": [{"name": "docs", "enabled": false}]}`,
			want: []string{"mcp_servers docs: every conversation has it from its next turn. This conversation keeps it off, set for it alone"}},
		{name: "a skill's file", was: release, is: release, touched: func(d *difference) { d.is.Digests = map[string]string{"skills/release": "other"} },
			want: []string{"skill release: every conversation has it from its next turn"}},
		{name: "a harness", was: "harness: codex\n", is: "harness: pi\n", want: []string{"harness: new conversations use pi"}},
		{name: "no harness", was: "harness: codex\n", want: []string{"harness: creating a conversation has to name one"}},
		{name: "the setup script", was: "environment:\n  setup: a.sh\n", is: "environment:\n  setup: a.sh\n", touched: func(d *difference) { d.is.Digests = map[string]string{"a.sh": "other"} },
			want: []string{"environment.setup: runs in the next sandbox. Run it yourself to have it now"}},
		{name: "no setup script", was: "environment:\n  setup: a.sh\n", want: []string{"environment.setup: no script runs in the next sandbox"}},
		{name: "secrets", was: "secrets:\n  - name: A\n", is: "secrets:\n  - name: B\n  - name: C\n", touched: func(d *difference) { d.unset = []string{"C"} },
			want: []string{
				"secret A: no longer listed. Its value stays, and only the developer can delete it",
				"secret B: has a value",
				"secret C: has no value yet. Only the developer can set it",
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := &difference{was: saying(t, c.was), is: saying(t, c.is), own: &corev1.LayerConfig{}}
			if c.own != "" {
				if err := corejson.Unmarshal([]byte(c.own), d.own); err != nil {
					t.Fatal(err)
				}
			}
			if c.touched != nil {
				c.touched(d)
			}
			if got := d.lines(); !slices.Equal(got, c.want) {
				t.Errorf("the lines are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
		})
	}
}
