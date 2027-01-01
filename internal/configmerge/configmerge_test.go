// SPDX-License-Identifier: AGPL-3.0-only

package configmerge

import (
	"slices"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
)

func mcp(name, url string, enabled bool) *corev1.MCPServerConfig {
	return &corev1.MCPServerConfig{Name: name, Kind: "http", Url: url, Enabled: enabled}
}

func full(s *corev1.MCPServerConfig) *corev1.LayerMCPServer {
	return &corev1.LayerMCPServer{Entry: &corev1.LayerMCPServer_Full{Full: s}}
}

func only(name string, enabled bool) *corev1.LayerMCPServer {
	return &corev1.LayerMCPServer{Entry: &corev1.LayerMCPServer_EnabledOnly{EnabledOnly: &corev1.EnabledOnlyEntry{Name: name, Enabled: enabled}}}
}

func servers(list ...*corev1.LayerMCPServer) *corev1.LayerConfig {
	return &corev1.LayerConfig{McpServers: list}
}

func TestMerge(t *testing.T) {
	for _, tc := range []struct {
		name  string
		agent *corev1.Config
		over  []*corev1.LayerConfig
		want  *corev1.Config
	}{
		{
			name:  "a session disables a template entry",
			agent: &corev1.Config{McpServers: []*corev1.MCPServerConfig{mcp("gh", "https://a.example.com", true)}},
			over:  []*corev1.LayerConfig{{}, servers(only("gh", false))},
			want:  &corev1.Config{McpServers: []*corev1.MCPServerConfig{mcp("gh", "https://a.example.com", false)}},
		},
		{
			name:  "the template changes the disabled entry's url",
			agent: &corev1.Config{McpServers: []*corev1.MCPServerConfig{mcp("gh", "https://b.example.com", true)}},
			over:  []*corev1.LayerConfig{{}, servers(only("gh", false))},
			want:  &corev1.Config{McpServers: []*corev1.MCPServerConfig{mcp("gh", "https://b.example.com", false)}},
		},
		{
			name:  "an orphan enabled-only entry has no effect",
			agent: &corev1.Config{},
			over:  []*corev1.LayerConfig{{}, servers(only("gh", false))},
			want:  &corev1.Config{},
		},
		{
			name:  "a higher full entry replaces the definition and the flag",
			agent: &corev1.Config{McpServers: []*corev1.MCPServerConfig{mcp("gh", "https://a.example.com", true)}},
			over:  []*corev1.LayerConfig{servers(only("gh", false)), servers(full(mcp("gh", "https://c.example.com", true)))},
			want:  &corev1.Config{McpServers: []*corev1.MCPServerConfig{mcp("gh", "https://c.example.com", true)}},
		},
		{
			name:  "the highest flag wins over a lower full entry's",
			agent: &corev1.Config{Plugins: []*corev1.PluginConfig{{Name: "review", Enabled: false}}},
			over: []*corev1.LayerConfig{
				{Plugins: []*corev1.LayerPlugin{{Entry: &corev1.LayerPlugin_Full{Full: &corev1.PluginConfig{Name: "review", Source: proto.String("mkt"), Enabled: false}}}}},
				{Plugins: []*corev1.LayerPlugin{{Entry: &corev1.LayerPlugin_EnabledOnly{EnabledOnly: &corev1.EnabledOnlyEntry{Name: "review", Enabled: true}}}}},
			},
			want: &corev1.Config{Plugins: []*corev1.PluginConfig{{Name: "review", Source: proto.String("mkt"), Enabled: true}}},
		},
		{
			name:  "env merges by key, single fields come from the highest layer",
			agent: &corev1.Config{Model: proto.String("a"), Env: map[string]string{"X": "1", "Y": "1"}},
			over:  []*corev1.LayerConfig{{Model: proto.String("b"), Env: map[string]string{"Y": "2"}}, {Effort: proto.String("high")}},
			want:  &corev1.Config{Model: proto.String("b"), Effort: proto.String("high"), Env: map[string]string{"X": "1", "Y": "2"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := proto.Clone(tc.agent)
			got, own := tc.agent, &corev1.LayerConfig{}
			for _, l := range tc.over {
				got, own = Merge(got, l), Merge(own, l)
			}
			if !proto.Equal(got, tc.want) {
				t.Fatalf("merged %v, want %v", got, tc.want)
			}
			if at := Merge(tc.agent, own); !proto.Equal(at, tc.want) {
				t.Fatalf("the layers merged first give %v, want %v", at, tc.want)
			}
			if !proto.Equal(tc.agent, before) {
				t.Fatalf("the merge changed what is below to %v", tc.agent)
			}
		})
	}
}

func TestASessionsOwnConfigHasItsEntriesByName(t *testing.T) {
	own := Merge(servers(full(mcp("m", "https://m", true))), servers(only("z", false), full(mcp("a", "https://a", true)), only("m", false)))
	want := servers(full(mcp("a", "https://a", true)), full(mcp("m", "https://m", false)), only("z", false))
	if !proto.Equal(own, want) {
		t.Fatalf("the own config is %v, want %v", own, want)
	}
}

func TestDiffer(t *testing.T) {
	a := &corev1.Config{Model: proto.String("m"), Effort: proto.String("high"), Env: map[string]string{"A": "1"},
		McpServers: []*corev1.MCPServerConfig{mcp("same", "https://x", true), mcp("off", "https://y", true), mcp("gone", "https://z", true)}}
	b := &corev1.Config{Model: proto.String("m"), Speed: proto.String("fast"), Env: map[string]string{"A": "2"},
		McpServers: []*corev1.MCPServerConfig{mcp("same", "https://x", true), mcp("off", "https://y", false)}, Rules: &corev1.Rules{Deny: []string{"Bash"}}}
	want := []string{"effort", "env", "mcpServers.gone", "mcpServers.off", "rules", "speed"}
	if got := Differ(a, b); !slices.Equal(got, want) || !slices.Equal(Differ(b, a), want) || len(Differ(a, a)) != 0 {
		t.Fatalf("they differ at %v, want %v", got, want)
	}
	for path, is := range map[string]bool{"model": At(b, "model") == "m", "speed": At(b, "speed") == "fast", "rules": At(b, "rules") == b.Rules,
		"mcpServers.off": At(b, "mcpServers.off") == b.McpServers[1], "mcpServers.gone": At(b, "mcpServers.gone") == nil, "effort": At(b, "effort") == nil} {
		if !is {
			t.Errorf("at %s is %v", path, At(b, path))
		}
	}
}

func TestPaths(t *testing.T) {
	c := &corev1.Config{
		Model:      proto.String("claude-opus-5-5"),
		Env:        map[string]string{"A": "1"},
		McpServers: []*corev1.MCPServerConfig{mcp("github", "https://x", true)},
		Skills:     []*corev1.SkillConfig{{Name: "review", Files: map[string][]byte{"SKILL.md": []byte("x")}}},
	}
	paths, err := Paths(c)
	if want := []string{"env", "mcpServers.github", "model", "skills.review"}; err != nil || !slices.Equal(paths, want) {
		t.Fatalf("the paths are %v, %v, want %v", paths, err, want)
	}
	back := &corev1.Config{}
	Take(back, c, paths...)
	if !proto.Equal(back, c) {
		t.Fatalf("the paths give %v, want %v", back, c)
	}
	if Take(back, &corev1.Config{Model: proto.String("m")}, "model", "skills.review", "mcpServers.other"); back.GetModel() != "m" || len(back.Skills) != 0 ||
		!proto.Equal(Entry(back, "mcpServers.github"), c.McpServers[0]) || Entry(back, "skills.review") != nil {
		t.Fatalf("taking some paths gives %v", back)
	}
	before := proto.Clone(back)
	if Take(back, c, "bogus", "mcpServers", "model.x", "env.A", "rules.", ""); !proto.Equal(back, before) || Entry(c, "model.x") != nil || Entry(c, "skills") != nil {
		t.Fatalf("paths that name nothing give %v", back)
	}
	if none, err := Paths(&corev1.Config{Env: map[string]string{}}); err != nil || len(none) != 0 {
		t.Fatalf("an empty config has the paths %v, %v", none, err)
	}
	for name, bad := range map[string]proto.Message{
		"no name":   servers(full(mcp("", "https://x", true))),
		"no entry":  servers(&corev1.LayerMCPServer{}),
		"one twice": servers(only("a", true), full(mcp("a", "https://x", true))),
	} {
		if _, err := Paths(bad); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
