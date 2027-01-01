// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalCredentials(t *testing.T) {
	if os.Getenv("AGENTSDK_RECORD") != "1" && os.Getenv("AGENTSDK_E2E") != "1" {
		t.Skip("set AGENTSDK_RECORD=1 or AGENTSDK_E2E=1")
	}
	Isolate(t)
	RequirePinnedCLIs(t)

	claude := ClaudeEnv(t)
	if os.Getenv("CLAUDE_CONFIG_DIR") != claude.Home || len(claude.Secrets) == 0 {
		t.Fatal("ClaudeEnv did not prepare the harness home and credentials")
	}
	codex := CodexEnv(t)
	if _, err := os.Stat(filepath.Join(codex.Home, "auth.json")); err != nil {
		t.Fatalf("codex login wrote no auth.json: %v", err)
	}
	if len(codex.Secrets) == 0 {
		t.Fatal("CodexEnv loaded no credential")
	}
}

func TestSetCodexDeveloperInstructions(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	writeFile(t, path, "model = \"m\"\n\n[features]\nflag = true\n")

	SetCodexDeveloperInstructions(t, home, `Use "apply_patch".`)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "developer_instructions = \"Use \\\"apply_patch\\\".\"\nmodel = \"m\"\n\n[features]\nflag = true\n"
	if string(data) != want {
		t.Fatalf("config.toml =\n%s\nwant\n%s", data, want)
	}
}

func TestSecondModel(t *testing.T) {
	vars, err := parseEnvFile([]byte("ANTHROPIC_MODEL=a\nAGENTSDK_SECOND_MODEL=\"b\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	model, rest := secondModel(vars)
	if model != "b" {
		t.Errorf("second model = %q, want b", model)
	}
	if len(rest) != 1 || rest[0].Key != "ANTHROPIC_MODEL" {
		t.Errorf("remaining variables = %v, want ANTHROPIC_MODEL only", rest)
	}
	if model, _ := secondModel(vars[:1]); model != "" {
		t.Errorf("second model without the variable = %q, want empty", model)
	}
}

func TestPiHomeFiles(t *testing.T) {
	vars, err := parseEnvFile([]byte("ANTHROPIC_API_KEY=k1\nAGENTSDK_PI_PROVIDER=anthropic\nAGENTSDK_PI_MODEL=m1\n"))
	if err != nil {
		t.Fatal(err)
	}
	files, rest, err := piHomeFiles(vars)
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 1 || rest[0].Key != "ANTHROPIC_API_KEY" {
		t.Errorf("remaining variables = %v, want ANTHROPIC_API_KEY only", rest)
	}
	if _, ok := files["models.json"]; ok {
		t.Error("models.json written without an endpoint")
	}
	var settings map[string]any
	if err := json.Unmarshal(files["settings.json"], &settings); err != nil {
		t.Fatal(err)
	}
	if settings["defaultProvider"] != "anthropic" || settings["defaultModel"] != "m1" || settings["defaultProjectTrust"] != "always" {
		t.Errorf("settings = %v", settings)
	}

	vars, _ = parseEnvFile([]byte("ANTHROPIC_API_KEY=k1\nANTHROPIC_BASE_URL=http://proxy.example.test\nAGENTSDK_PI_PROVIDER=anthropic\n"))
	files, rest, err = piHomeFiles(vars)
	if got, want := strings.Join(strings.Fields(string(files["models.json"])), ""), `{"providers":{"anthropic":{"baseUrl":"http://proxy.example.test"}}}`; err != nil || len(rest) != 1 || got != want {
		t.Errorf("models.json = %s, %v, %v, want %s and the key alone", got, rest, err, want)
	}

	vars, _ = parseEnvFile([]byte("AGENTSDK_PI_BASE_URL=http://proxy.example.test/v1\nAGENTSDK_PI_API_KEY=k2\nAGENTSDK_PI_MODEL=m2\n"))
	files, rest, err = piHomeFiles(vars)
	if err != nil || len(rest) != 0 {
		t.Fatalf("piHomeFiles = %v, %v", rest, err)
	}
	var models struct {
		Providers map[string]struct {
			BaseURL string `json:"baseUrl"`
			API     string `json:"api"`
			APIKey  string `json:"apiKey"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(files["models.json"], &models); err != nil {
		t.Fatal(err)
	}
	if p := models.Providers["paddock"]; p.BaseURL != "http://proxy.example.test/v1" || p.API != "openai-completions" || p.APIKey != "k2" {
		t.Errorf("provider = %+v", p)
	}
	if err := json.Unmarshal(files["settings.json"], &settings); err != nil || settings["defaultProvider"] != "paddock" || settings["defaultModel"] != "m2" {
		t.Errorf("settings = %v, %v", settings, err)
	}

	vars, _ = parseEnvFile([]byte("AGENTSDK_PI_BASE_URL=http://proxy.example.test/v1\n"))
	if _, _, err := piHomeFiles(vars); err == nil {
		t.Error("piHomeFiles accepted an endpoint without a model and a key")
	}
}
