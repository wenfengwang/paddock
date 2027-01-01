// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func ptr[T any](v T) *T { return &v }

func TestRefuse(t *testing.T) {
	little := Takes{Name: "x", Modes: errors.New("no modes"), Speeds: errors.New("no fast speed")}
	much := Takes{Name: "x", SmallModel: true, Rules: true, Marketplaces: true, Plugins: true, Fast: "fast mode"}
	of := func(model string, effort types.Effort, speed types.Speed, mode types.PermissionMode) *corev1.Config {
		return &corev1.Config{Model: &model, Effort: ptr(string(effort)), Speed: ptr(string(speed)), PermissionMode: ptr(string(mode))}
	}
	with := func(c *corev1.Config) *corev1.Config {
		c.SmallModel, c.Rules = ptr("s"), &corev1.Rules{Allow: []string{"r"}}
		c.Marketplaces, c.Plugins = []*corev1.MarketplaceConfig{{Name: "a"}}, []*corev1.PluginConfig{{Name: "p"}}
		return c
	}
	all := with(of("m", types.EffortHigh, types.SpeedFast, types.PermissionWorkspace))
	fast := with(of("f", types.EffortHigh, types.SpeedFast, types.PermissionWorkspace))
	models := map[string]adapter.ModelInfo{"m": {Efforts: []types.Effort{types.EffortLow}}, "f": {Efforts: []types.Effort{types.EffortHigh}, Fast: true}}
	env := &corev1.Config{Env: map[string]string{"A": "1", "TOKEN": "2", "HOME": "3", "B=C": "4"}}
	server := func(kind, command string) *corev1.Config {
		return &corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "s", Kind: kind, Command: command}}}
	}
	skills := &corev1.Config{Skills: []*corev1.SkillConfig{{Name: "k", Files: map[string][]byte{"SKILL.md": nil}}, {Name: "out", Files: map[string][]byte{"SKILL.md": nil, "../x": nil}}}}
	for _, c := range []struct {
		takes  Takes
		s      *corev1.Config
		models map[string]adapter.ModelInfo
		want   map[string]string
	}{
		{little, of("m", types.EffortHigh, types.SpeedStandard, types.PermissionBypass), nil, map[string]string{}},
		{little, all, nil, map[string]string{"smallModel": "unsupported", "rules": "unsupported", "permissionMode": "no modes", "speed": "no fast speed", "marketplaces.a": "unsupported", "plugins.p": "unsupported"}},
		{much, all, nil, map[string]string{}},
		{much, fast, models, map[string]string{}},
		{much, all, models, map[string]string{"effort": "x: model m does not offer effort high: unsupported reasoning effort", "speed": "x: model m has no fast mode"}},
		{much, env, nil, map[string]string{"env": "x: bad env key \"B=C\"\nx: env TOKEN is set by the adapter and cannot be changed"}},
		{much, server("stdio", "c"), nil, map[string]string{}},
		{much, server("stdio", ""), nil, map[string]string{"mcpServers.s": "x: MCP server s: stdio needs a command"}},
		{much, server("http", ""), nil, map[string]string{"mcpServers.s": "x: MCP server s: http needs a url"}},
		{much, server("sse", ""), nil, map[string]string{"mcpServers.s": `x: MCP server s: unknown MCP server kind "sse"`}},
		{little, skills, nil, map[string]string{"skills.out": `file "../x" is outside the skill folder`}},
	} {
		got := map[string]string{}
		for path, err := range c.takes.Refuse(c.s, map[string]string{"TOKEN": ""}, c.models) {
			got[path] = err.Error()
		}
		if !maps.Equal(got, c.want) {
			t.Errorf("Refuse = %q, want %q", got, c.want)
		}
	}
	if err := much.Refuse(all, nil, models)["effort"]; !errors.Is(err, adapter.ErrEffortUnsupported) {
		t.Errorf("the effort's refusal is %v", err)
	}
}

func TestEnvironment(t *testing.T) {
	t.Setenv("PADDOCK_TEST_KEPT", "own")
	t.Setenv("PADDOCK_TEST_GONE", "own")
	env := Environment(map[string]string{"PADDOCK_TEST_KEPT": "first", "PADDOCK_TEST_SET": "first", "PADDOCK_TEST_GONE": "", "BAD=KEY": "x"}, map[string]string{"PADDOCK_TEST_SET": "second"})
	_, gone := env["PADDOCK_TEST_GONE"]
	_, bad := env["BAD=KEY"]
	if env["PADDOCK_TEST_KEPT"] != "first" || env["PADDOCK_TEST_SET"] != "second" || gone || bad || env["PATH"] != os.Getenv("PATH") {
		t.Errorf("kept %q, set %q, gone still there %t, bad key there %t", env["PADDOCK_TEST_KEPT"], env["PADDOCK_TEST_SET"], gone, bad)
	}
}

func TestHad(t *testing.T) {
	server := func(name, command string, on bool) *corev1.MCPServerConfig {
		return &corev1.MCPServerConfig{Name: name, Kind: string(types.MCPStdio), Command: command, Enabled: on}
	}
	fact := func(name, command string, state types.MCPState) *corev1.LiveMCPServer {
		return ServerFact(server(name, command, true), state, types.ScopeHome)
	}
	skill := func(name string) *corev1.SkillConfig {
		return &corev1.SkillConfig{Name: name, Files: map[string][]byte{"SKILL.md": []byte("x")}, Enabled: true}
	}
	now := &corev1.Config{Model: ptr("m"), Effort: ptr("high"), Rules: &corev1.Rules{Allow: []string{"a", "b"}}, Env: map[string]string{"SAME": "1", "OTHER": "1", "MISSING": "1", "OUT": ""},
		McpServers: []*corev1.MCPServerConfig{server("same", "c", true), server("off", "c", false), server("other", "c", true), server("missing", "c", true)},
		Skills:     []*corev1.SkillConfig{skill("same"), skill("other"), skill("off")}}
	last := &corev1.Config{Speed: ptr("fast"), Env: map[string]string{"LAST": "1", "SAME": "0"}, McpServers: []*corev1.MCPServerConfig{server("last", "c", true), server("gone", "c", true), server("same", "d", true)}}
	servers := []*corev1.LiveMCPServer{fact("same", "c", types.MCPFailed), fact("off", "c", types.MCPDisabled), fact("other", "d", types.MCPLoaded), fact("last", "c", types.MCPLoaded), fact("its", "c", types.MCPLoaded)}
	skills := []*corev1.LiveSkill{{Name: "same", Enabled: true}, {Name: "other", Enabled: true}, {Name: "off"}}
	facts := &corev1.LiveFacts{Model: ptr("m"), SmallModel: ptr("its own"), Effort: ptr("low"), Speed: ptr("fast"), Rules: &corev1.Rules{Allow: []string{"b", "a"}},
		Env:        EnvFact(map[string]string{"SAME": "1", "OTHER": "2", "OUT": "1", "LAST": "1", "ITS": "1", "EMPTY": "", "OWN": "1"}, "OWN"),
		McpServers: &corev1.LiveMCPServerList{Values: servers}, Skills: &corev1.LiveSkillList{Values: skills}}
	if len(facts.Env.Values) != 5 {
		t.Errorf("the environment has %d variables", len(facts.Env.Values))
	}
	want := map[string]any{"effort": "low", "speed": "fast",
		"env":              map[string]*string{"OTHER": ptr("2"), "MISSING": nil, "OUT": ptr("1"), "LAST": ptr("1")},
		"mcpServers.other": servers[2], "mcpServers.last": servers[3], "mcpServers.missing": nil, "skills.other": skills[1], "skills.off": skills[2]}
	if got := Had(now, last, facts, func(s *corev1.SkillConfig) bool { return s.Name != "other" }); !reflect.DeepEqual(got, want) {
		t.Errorf("Had = %v, want %v", got, want)
	}
	if got := Had(now, last, &corev1.LiveFacts{}, nil); len(got) > 0 {
		t.Errorf("without facts Had = %v", got)
	}
}

func TestHadRules(t *testing.T) {
	rules := func(allow ...string) *corev1.Rules { return &corev1.Rules{Allow: allow} }
	for _, c := range []struct {
		name            string
		now, last, have *corev1.Rules
		had             bool
	}{
		{"all of them", rules("a", "b"), rules("a"), rules("b", "a"), false},
		{"one is missing", rules("a", "b"), rules("a", "b"), rules("a"), true},
		{"one is left", rules("a"), rules("a", "b"), rules("a", "b"), true},
		{"all are given up", nil, rules("a"), rules("a"), true},
		{"one from elsewhere", rules("a"), rules("a"), rules("a", "its own"), false},
	} {
		if got := Had(&corev1.Config{Rules: c.now}, &corev1.Config{Rules: c.last}, &corev1.LiveFacts{Rules: c.have}, nil); (got["rules"] == any(c.have)) != c.had || len(got) > 1 {
			t.Errorf("%s: Had = %v", c.name, got)
		}
	}
}

func TestEditJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir", "file.json")
	set := func(v any) func(map[string]any) error {
		return func(o map[string]any) error { o["a"] = v; return nil }
	}
	edit := func(want bool, f func(map[string]any) error) string {
		t.Helper()
		changed, err := EditJSON(nil, path, 0o600, f)
		data, _ := os.ReadFile(path)
		if err != nil || changed != want {
			t.Fatalf("EditJSON = %t, %v; the file is %s", changed, err, data)
		}
		return string(data)
	}
	if got := edit(false, func(map[string]any) error { return nil }); got != "" {
		t.Errorf("no change wrote %q", got)
	}
	if got := edit(true, set("x")); got != "{\n  \"a\": \"x\"\n}\n" {
		t.Errorf("the new file is %q", got)
	}
	if info, err := os.Stat(path); err != nil || info.Mode() != 0o600 {
		t.Errorf("the file is %v, %v", info, err)
	}
	text := `{"n":12345678901234567890,  "a":{"b":1}}`
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := edit(false, set(map[string]int{"b": 1})); got != text {
		t.Errorf("an equal value rewrote the file: %q", got)
	}
	edit(true, set(map[string]int{"x": 1, "y": 2}))
	edit(false, set(struct {
		Y int `json:"y"`
		X int `json:"x"`
	}{2, 1}))
	if got := edit(true, set(2)); !strings.Contains(got, "12345678901234567890") {
		t.Errorf("a number changed: %q", got)
	}
	if got := edit(true, func(o map[string]any) error {
		child, err := Object(o, "b")
		child["c"] = 1
		return err
	}); !strings.Contains(got, `"c": 1`) {
		t.Errorf("a new object: %q", got)
	}
	inNoObject := func(o map[string]any) error {
		delete(o, "b")
		_, err := Object(o, "a")
		return err
	}
	if changed, err := EditJSON(nil, path, 0o600, inNoObject); changed || err == nil || err.Error() != "read "+path+": a is not an object" {
		t.Errorf("an object that is a number: %t, %v", changed, err)
	}
	for _, broken := range []string{"{broken", `{"a":1} {"a":2}`, "[]"} {
		if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
			t.Fatal(err)
		}
		if changed, err := EditJSON(nil, path, 0o600, set(3)); changed || err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("%s: %t, %v", broken, changed, err)
		}
	}
	if err := os.WriteFile(path, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := edit(true, set("x")); got != "{\n  \"a\": \"x\"\n}\n" {
		t.Errorf("in place of null: %q", got)
	}
}

func TestWriteSkills(t *testing.T) {
	dir := t.TempDir()
	skill := func(name string) *corev1.SkillConfig {
		return &corev1.SkillConfig{Name: name, Files: map[string][]byte{"SKILL.md": []byte(name)}, Enabled: name != "off"}
	}
	for _, name := range []string{"own", "last", "off"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	was := time.Now().Add(-time.Hour)
	if err := errors.Join(writeSkill(nil, filepath.Join(dir, "same"), skill("same").Files), os.Chtimes(filepath.Join(dir, "same", "SKILL.md"), was, was)); err != nil {
		t.Fatal(err)
	}
	refused := adapter.Refused{}
	broken := &corev1.SkillConfig{Name: "broken", Enabled: true}
	WriteSkills(nil, dir, []*corev1.SkillConfig{skill("on"), skill(".."), skill("same"), broken}, []*corev1.SkillConfig{skill("last"), skill("off"), skill(".."), skill("on")}, refused)
	entries, _ := os.ReadDir(dir)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if info, err := os.Stat(filepath.Join(dir, "same", "SKILL.md")); err != nil || time.Since(info.ModTime()) < time.Minute {
		t.Errorf("a skill that was there was written again: %v", err)
	}
	if !slices.Equal(got, []string{"on", "own", "same"}) || fmt.Sprint(refused) != `map[skills...:invalid skill name ".." skills.broken:no SKILL.md]` {
		t.Errorf("the directory has %q, refused %v", got, refused)
	}
}
