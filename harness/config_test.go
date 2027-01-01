// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/mcp"
)

func TestHostLoadsOnlyConfiguredSkills(t *testing.T) {
	cfg := hostConfig(t)
	cfg.Instructions = "base prompt"
	cfg.Skills = []core.Skill{{Name: "inline", Files: map[string][]byte{"SKILL.md": []byte("inline instructions")}}}
	cfg.SkillDirs = []string{"skills/review"}
	for path, text := range map[string]string{
		filepath.Join(cfg.Home, "AGENTS.md"):                    "home instructions",
		filepath.Join(cfg.Dir, "AGENTS.md"):                     "project instructions",
		filepath.Join(cfg.Dir, "skills/review/SKILL.md"):        "review instructions",
		filepath.Join(cfg.Dir, "skills/review/notes/input.txt"): "attachment",
		filepath.Join(cfg.Dir, "skills/hidden/SKILL.md"):        "not configured",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c, files, err := cfg.load(cfg.Home)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(cfg.Home, "AGENTS.md"), filepath.Join(cfg.Dir, "AGENTS.md")}
	if !slices.Equal(files, want) || !strings.Contains(c.Instructions, "base prompt") ||
		!strings.Contains(c.Instructions, "home instructions") || !strings.Contains(c.Instructions, "project instructions") ||
		strings.Contains(c.Instructions, "review instructions") {
		t.Fatalf("instructions: %v, %q", files, c.Instructions)
	}
	cfg.Skills[0].Files["SKILL.md"][0] = 'X'
	if len(c.Skills) != 2 || string(c.Skills[0].Files["SKILL.md"]) != "inline instructions" ||
		c.Skills[1].Name != "review" || string(c.Skills[1].Files["SKILL.md"]) != "review instructions" ||
		string(c.Skills[1].Files["notes/input.txt"]) != "attachment" {
		t.Fatalf("loaded skills: %+v", c.Skills)
	}
	cfg.SkillDirs = []string{"skills"}
	if _, _, err := cfg.load(cfg.Home); err == nil {
		t.Fatal("a parent of skill directories is not a skill")
	}
}

func TestHostToolEnvironment(t *testing.T) {
	cfg := hostConfig(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MODEL_TOKEN", "model-secret")
	t.Setenv("OTHER_AUTH", "mcp-secret")
	cfg.Token = "model-secret"
	cfg.Servers = []mcp.Server{{Token: "mcp-secret"}}
	env := cfg.toolEnv()
	if !slices.Contains(env, "HOME="+home) || strings.Contains(strings.Join(env, "\n"), "-secret") {
		t.Fatal("the default environment replaced HOME or inherited credentials")
	}
	cfg.Env = []string{"KEY=value"}
	if !slices.Equal(cfg.toolEnv(), cfg.Env) {
		t.Fatal("the explicit environment was not used as-is")
	}
	cfg.Env = []string{}
	if env := cfg.toolEnv(); env == nil || len(env) != 0 {
		t.Fatal("an explicit empty environment must not inherit defaults")
	}
}

func TestHostHistoryRedaction(t *testing.T) {
	cfg := Config{Token: "private", Servers: []mcp.Server{{Token: "private-long"}}, Instructions: "hidden prompt",
		Redact: func(s string) string { return strings.ReplaceAll(s, "custom", "filtered") }}
	redact := cfg.redactor()
	cfg.Servers[0].Token = "changed"
	if got := redact("private private-long hidden prompt custom"); got != "[redacted] [redacted] [redacted] filtered" {
		t.Fatal("missing or incomplete redaction")
	}
}
