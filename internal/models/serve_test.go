// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

func TestProvidersFromFile(t *testing.T) {
	var ps []config.ModelProvider
	if err := json.Unmarshal([]byte(`[
		{"name":"a","protocols":["anthropic"],"api_key":"ka","base_url":"https://a.example/x"},
		{"name":"o","protocols":["openai"],"api_key":"ko"}]`), &ps); err != nil {
		t.Fatal(err)
	}
	file := &config.File{Models: config.Models{Providers: ps, Catalog: []config.Model{{ID: "m1", Provider: "a"}, {ID: "m2", Provider: "o"}, {ID: "m3", Provider: "o"}, {ID: "unbound"}}}}
	cfg := FileConfig(host.Deps{File: file})
	got := modelcatalog.FromFile(cfg.Models).Providers()
	if len(got) != 2 || got[0].Name != "a" || got[1].Name != "o" || !slices.Equal(got[0].Models, []string{"m1"}) || !slices.Equal(got[1].Models, []string{"m2", "m3"}) || cfg.Models.Providers[0].BaseURL != "https://a.example/x" || cfg.Models.Providers[0].APIKey.Value() != "ka" || cfg.Models.Providers[1].APIKey.Value() != "ko" {
		t.Fatal("model endpoint lost provider connections or bindings")
	}
}

func TestRuntimePublicOnlyFileVerifiesRuntimeTokens(t *testing.T) {
	seed, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := signedtoken.ParseKeys(seed)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.StdEncoding.EncodeToString(make([]byte, 32))
	path := filepath.Join(t.TempDir(), config.FileName)
	file := "deployment: { name: test }\n" +
		"database: { url: \"postgres://u:p@db:5432/paddock\" }\n" +
		"keys: { runtime_public: [" + keys.PublicKey() + "], encryption: " + enc + " }\n"
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(path, config.RoleModels)
	if err != nil {
		t.Fatal(err)
	}
	c := FileConfig(host.Deps{File: f})
	now := time.Now()
	tok, err := keys.Issue(signedtoken.AudienceModels, "agt_1", "prj_1", now, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if claims, err := c.RuntimeKeys.Verify(tok, signedtoken.AudienceModels, now); err != nil || claims.Project != "prj_1" {
		t.Fatalf("Verify = %+v, %v; want the runtime's token accepted", claims, err)
	}
}
