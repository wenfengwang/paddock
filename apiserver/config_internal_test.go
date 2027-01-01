// SPDX-License-Identifier: AGPL-3.0-only

package apiserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/modelcatalog"
)

func writeFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "paddock-server.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const apiFile = `database:
  url: postgres://localhost/paddock
keys:
  token: [AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=]
  encryption: BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc=
`

func TestLoadConfigCarriesTheDeploymentModels(t *testing.T) {
	cfg, err := LoadConfig(writeFile(t, apiFile+`models:
  providers:
    - { name: corp, protocols: [anthropic], api_key: k, base_url: "https://llm.example" }
    - { name: oa, protocols: [openai], api_key: k }
  catalog:
    claude-opus-5-5: {provider: corp}
    house-model: {provider: corp, context_window: 4321}
    gpt-5.5: {provider: oa}
    claude-haiku-5-5: {context_window: 5678}
`))
	if err != nil {
		t.Fatal(err)
	}
	models := modelcatalog.FromFile(cfg.file.Models)
	for model, provider := range map[string]string{"claude-opus-5-5": "corp", "house-model": "corp", "gpt-5.5": "oa"} {
		if p, ok := models.Route(model); !ok || p != provider {
			t.Errorf("model %s: provider %+v, %v; want %s", model, p, ok, provider)
		}
	}
	if m, ok := models.Lookup("house-model"); !ok || m.ContextWindow != 4321 {
		t.Fatal("lost catalog metadata")
	}
	if _, ok := models.Route("claude-haiku-5-5"); ok {
		t.Error("a model no provider of the file lists is offered")
	}
}

func TestLoadConfigWithoutModelProvidersOffersNoModels(t *testing.T) {
	cfg, err := LoadConfig(writeFile(t, apiFile))
	if err != nil {
		t.Fatal(err)
	}
	if ps := modelcatalog.FromFile(cfg.file.Models).Providers(); len(ps) != 0 {
		t.Errorf("deployment providers = %+v, want none", ps)
	}
	if cfg.file.API.Listen.HTTP != ":8080" || cfg.file.Gateway.InternalAddr != "gateway:9090" || cfg.file.Runtime.InternalAddr != "runtime:9090" {
		t.Errorf("defaults: %+v %+v %+v", cfg.file.API, cfg.file.Gateway, cfg.file.Runtime)
	}
}

func TestLoadConfigReportsEveryProblem(t *testing.T) {
	_, err := LoadConfig(writeFile(t, "keys:\n  encryption: short\nserver:\n  listen: { http: \"127.0.0.1:8080\" }\n"))
	if err == nil {
		t.Fatal("LoadConfig accepted a broken file")
	}
	for _, want := range []string{"database.url: required", "keys.token: required", "keys.encryption:", "server:"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
}

func TestLoadConfigRefusesASandboxSection(t *testing.T) {
	_, err := LoadConfig(writeFile(t, apiFile+`sandbox:
  providers:
    - { name: local, kind: local, default: true, idle_sleep_seconds: 900 }
`))
	if err == nil {
		t.Fatal("LoadConfig accepted an api file with a sandbox section")
	}
	for _, want := range []string{"sandbox: only the runtime reads it; list sandbox instances in the runtime's file", "sandbox.providers[0].kind: local is only run by paddock server"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
}
