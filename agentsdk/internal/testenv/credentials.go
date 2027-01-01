// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type HarnessEnv struct {
	Home        string
	Secrets     []string
	SecondModel string
}

const SecondModelVar = "AGENTSDK_SECOND_MODEL"

func secondModel(vars []envVar) (string, []envVar) {
	var model string
	var rest []envVar
	for _, v := range vars {
		if v.Key == SecondModelVar {
			model = v.Value
			continue
		}
		rest = append(rest, v)
	}
	return model, rest
}

func LocalDir(t testing.TB) string {
	t.Helper()
	return filepath.Join(RepoRoot(t), ".harness-local")
}

func ClaudeEnv(t *testing.T) HarnessEnv {
	t.Helper()
	model, vars := secondModel(readEnvFile(t, filepath.Join(LocalDir(t), "claude.env")))
	for _, v := range vars {
		t.Setenv(v.Key, v.Value)
	}
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	return HarnessEnv{Home: home, Secrets: secretValues(vars), SecondModel: model}
}

func CodexEnv(t *testing.T) HarnessEnv {
	t.Helper()
	dir := LocalDir(t)
	model, vars := secondModel(readEnvFile(t, filepath.Join(dir, "codex.env")))
	var key string
	for _, v := range vars {
		if v.Key == "OPENAI_API_KEY" {
			key = v.Value
		}
	}
	if key == "" {
		t.Fatal("testenv: .harness-local/codex.env does not set OPENAI_API_KEY")
	}
	config, err := os.ReadFile(filepath.Join(dir, "codex-config.toml"))
	if err != nil {
		t.Fatalf("testenv: read .harness-local/codex-config.toml: %v", err)
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), config, 0o600); err != nil {
		t.Fatalf("testenv: write config.toml: %v", err)
	}
	secrets := append(secretValues(vars), tomlSecretValues(config)...)

	cmd := exec.Command(filepath.Join(ToolsBin(t), "codex"), "login", "--with-api-key")
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	cmd.Stdin = strings.NewReader(key + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		s := NewScrubber(secrets)
		t.Fatalf("testenv: codex login: %v\n%s", err, s.Scrub(out))
	}
	return HarnessEnv{Home: home, Secrets: secrets, SecondModel: model}
}

const (
	PiProviderVar = "AGENTSDK_PI_PROVIDER"
	PiModelVar    = "AGENTSDK_PI_MODEL"
	PiBaseURLVar  = "AGENTSDK_PI_BASE_URL"
	PiAPIKeyVar   = "AGENTSDK_PI_API_KEY"
	piEndpoint    = "paddock"
)

func PiEnv(t *testing.T) HarnessEnv {
	t.Helper()
	path := filepath.Join(LocalDir(t), "pi.env")
	if _, err := os.Stat(path); err != nil {
		t.Skip("testenv: .harness-local/pi.env is missing: no credentials for the real Pi")
	}
	model, vars := secondModel(readEnvFile(t, path))
	files, rest, err := piHomeFiles(vars)
	if err != nil {
		t.Fatalf("testenv: %s: %v", path, err)
	}
	for _, v := range rest {
		t.Setenv(v.Key, v.Value)
	}
	home := t.TempDir()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(home, name), data, 0o600); err != nil {
			t.Fatalf("testenv: write %s: %v", name, err)
		}
	}
	t.Setenv("PI_CODING_AGENT_DIR", home)
	return HarnessEnv{Home: home, Secrets: secretValues(vars), SecondModel: model}
}

func piHomeFiles(vars []envVar) (map[string][]byte, []envVar, error) {
	settings := map[string]any{"defaultProjectTrust": "always", "quietStartup": true, "enableInstallTelemetry": false}
	var provider, model, baseURL, apiKey string
	var rest []envVar
	providers := map[string]any{}
	for _, v := range vars {
		switch v.Key {
		case PiProviderVar:
			provider = v.Value
		case PiModelVar:
			model = v.Value
		case PiBaseURLVar:
			baseURL = v.Value
		case PiAPIKeyVar:
			apiKey = v.Value
		case "ANTHROPIC_BASE_URL":
			providers["anthropic"] = map[string]any{"baseUrl": v.Value}
		default:
			rest = append(rest, v)
		}
	}
	files := map[string][]byte{}
	if baseURL != "" {
		if model == "" || apiKey == "" {
			return nil, nil, fmt.Errorf("%s needs %s and %s", PiBaseURLVar, PiModelVar, PiAPIKeyVar)
		}
		provider = piEndpoint
		providers[piEndpoint] = map[string]any{
			"baseUrl": baseURL,
			"api":     "openai-completions",
			"apiKey":  apiKey,
			"compat":  map[string]any{"supportsDeveloperRole": false, "supportsReasoningEffort": false},
			"models":  []any{map[string]any{"id": model}},
		}
	}
	if len(providers) != 0 {
		data, err := json.MarshalIndent(map[string]any{"providers": providers}, "", "  ")
		if err != nil {
			return nil, nil, fmt.Errorf("encode models.json: %w", err)
		}
		files["models.json"] = data
	}
	if provider != "" {
		settings["defaultProvider"] = provider
	}
	if model != "" {
		settings["defaultModel"] = model
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, nil, fmt.Errorf("encode settings.json: %w", err)
	}
	files["settings.json"] = data
	return files, rest, nil
}

const CodexApplyPatchInstructions = "Create and edit files with the apply_patch tool, not with shell commands."

func SetCodexDeveloperInstructions(t testing.TB, home, text string) {
	t.Helper()
	path := filepath.Join(home, "config.toml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("testenv: read config.toml: %v", err)
	}
	line := "developer_instructions = " + strconv.Quote(text) + "\n"
	if err := os.WriteFile(path, append([]byte(line), config...), 0o600); err != nil {
		t.Fatalf("testenv: write config.toml: %v", err)
	}
}

type envVar struct{ Key, Value string }

func readEnvFile(t testing.TB, path string) []envVar {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("testenv: credentials file %s is missing or unreadable", path)
	}
	vars, err := parseEnvFile(data)
	if err != nil {
		t.Fatalf("testenv: %s: %v", path, err)
	}
	return vars
}

func parseEnvFile(data []byte) ([]envVar, error) {
	var out []envVar
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return nil, fmt.Errorf("line %d is not KEY=VALUE", n)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		out = append(out, envVar{key, value})
	}
	return out, sc.Err()
}

func secretValues(vars []envVar) []string {
	var out []string
	for _, v := range vars {
		k := strings.ToUpper(v.Key)
		if v.Value != "" && containsAny(k, "TOKEN", "KEY", "SECRET", "PASSWORD", "URL") {
			out = append(out, v.Value)
		}
	}
	return out
}

func tomlSecretValues(data []byte) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		key, value, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(key))
		v := strings.Trim(strings.TrimSpace(value), `"'`)
		if v == "" || k == "env_key" {
			continue
		}
		if containsAny(k, "url", "token", "secret", "password", "api_key") {
			out = append(out, v)
		}
	}
	return out
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
