// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/wenfengwang/paddock/internal/models/vendors"
)

var geminiModels = []string{"gemini-3.5-flash", "gemini-4-carbon", "gemini-4-neon", "gemini-4-hydrogen", "gemini-helium", "custom-text", "unknown"}

func TestOneCatalogPerProcess(t *testing.T) {
	first := newEnv(t)
	second := newEnv(t)
	for _, key := range []schemas.ModelProvider{schemas.Gemini, custom + schemas.Gemini} {
		c := schemas.CapabilitiesFor(key, "gemini-helium")
		if c == nil || c.SupportsReasoning == nil || !*c.SupportsReasoning || !slices.Equal(c.ReasoningEffortLevels, []string{"minimal", "low", "medium", "high", "xhigh"}) {
			t.Fatalf("missing complete vendor efforts on %s", key)
		}
		c.ReasoningEffortLevels[0] = "wrong"
		if schemas.CapabilitiesFor(key, "gemini-helium").ReasoningEffortLevels[0] != "minimal" {
			t.Fatal("shared mutable effort list")
		}
	}
	for _, key := range []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, custom + schemas.OpenAI, custom + schemas.Anthropic, "other"} {
		if schemas.CapabilitiesFor(key, "gemini-helium") != nil {
			t.Fatalf("Gemini facts leaked to %s", key)
		}
	}
	if schemas.CapabilitiesFor(schemas.Gemini, "unknown") != nil {
		t.Fatal("invented unknown facts")
	}
	changed := endpointModels(t)
	changed.Catalog[0].ContextWindow++
	if h, err := Start(t.Context(), Config{Models: changed}); err == nil || h != nil || !strings.Contains(err.Error(), "different model catalog") {
		t.Fatalf("started a conflicting endpoint: %v", err)
	}
	c := loadTranslations(t)["codex-gemini"]
	var wg sync.WaitGroup
	for _, check := range []struct {
		e        *env
		id, want string
	}{{first, "gemini-helium", "xhigh"}, {second, "gemini-4-carbon", "high"}} {
		wg.Go(func() {
			for range 4 {
				_, _, sent := check.e.send(t, c, func(b []byte) []byte {
					b, _ = sjson.SetBytes(b, "model", check.id)
					b, _ = sjson.SetBytes(b, "reasoning.effort", "xhigh")
					return b
				})
				if got := effortOf(vendors.Gemini, sent.Body); got != check.want {
					t.Errorf("%s: got %s, want %s", check.id, got, check.want)
				}
			}
		})
	}
	wg.Wait()
}

func TestTranslatedGeminiCatalogEffort(t *testing.T) {
	x := newEnv(t)
	x.projects.put(vendors.Provider{Project: projectID, Name: "byok", Kind: vendors.Gemini, BaseURL: x.gemini.srv.URL,
		APIKey: "project-test-key", Models: geminiModels, Status: statusOK})
	cs := loadTranslations(t)
	for _, fixture := range []string{"codex-gemini", "claude-code-gemini-tools"} {
		t.Run(fixture, func(t *testing.T) {
			c := cs[fixture]
			for model := range geminiEffortFallbacks {
				for _, effort := range []string{"low", "medium", "high", "xhigh", "max", "none"} {
					x.checkGeminiEffort(t, c, model, effort, wantGeminiEffort(model, effort))
				}
				x.checkGeminiEffort(t, c, model, "", "")
				x.checkGeminiEffort(t, c, model, "implicit", "")
			}
			if inboundOf(c) == vendors.OpenAI {
				x.checkGeminiEffort(t, c, "gemini-helium", "minimal", "minimal")
			}
			x.checkGeminiEffort(t, c, "unknown", "high", "")
			x.checkGeminiEffort(t, c, "custom-text", "xhigh", "xhigh")
		})
	}
}

func (x *env) checkGeminiEffort(t *testing.T, c translation, model, effort, want string) {
	t.Helper()
	path := "reasoning.effort"
	if inboundOf(c) == vendors.Anthropic {
		path = "output_config.effort"
	}
	switch effort {
	case "":
		for _, k := range []string{"reasoning", "thinking", "output_config"} {
			c.Body, _ = sjson.Delete(c.Body, k)
		}
	case "implicit":
		c.Body, _ = sjson.Delete(c.Body, path)
	default:
		c.Body, _ = sjson.Set(c.Body, path, effort)
	}
	for _, stream := range []bool{true, false} {
		replay := c
		method := "streamGenerateContent"
		if !stream {
			replay.ContentType, replay.Response = "application/json", wholeGemini(c.Response)
			method = "generateContent"
		}
		for _, prefix := range []string{"", "byok/"} {
			resp, _, sent := x.send(t, replay, func(body []byte) []byte {
				body, _ = sjson.SetBytes(body, "model", prefix+model)
				body, _ = sjson.SetBytes(body, "stream", stream)
				return body
			})
			uri, _, _ := strings.Cut(sent.URI, "?")
			thinking := gjson.GetBytes(sent.Body, "generationConfig.thinkingConfig")
			level := thinking.Get("thinkingLevel")
			if resp.StatusCode != http.StatusOK || uri != "/v1beta/models/"+model+":"+method ||
				level.String() != want || level.Exists() != (want != "") || effort == "" && thinking.Exists() {
				t.Errorf("%s%s stream=%t effort=%q: status %d, URI %s, thinkingConfig=%s, want level %q", prefix, model, stream, effort, resp.StatusCode, uri, thinking.Raw, want)
			}
		}
	}
}

func TestUnboundModelThroughProject(t *testing.T) {
	x := newEnv(t)
	x.projects.put(vendors.Provider{Project: projectID, Name: "own", Kind: vendors.Gemini, BaseURL: x.gemini.srv.URL, APIKey: "test-project-key", Models: []string{"project-text"}, Status: statusOK})
	if r, _ := x.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"project-text","input":"hello"}`)); r.StatusCode != http.StatusBadRequest || x.gemini.count() != 0 {
		t.Fatal("facts without a binding opened a deployment route")
	}
	c := loadTranslations(t)["codex-gemini"]
	r, _, sent := x.send(t, c, func(b []byte) []byte {
		b, _ = sjson.SetBytes(b, "model", "own/project-text")
		b, _ = sjson.SetBytes(b, "reasoning.effort", "xhigh")
		return b
	})
	if r.StatusCode != http.StatusOK || !strings.HasPrefix(sent.URI, "/v1beta/models/project-text:") || effortOf(vendors.Gemini, sent.Body) != "xhigh" {
		t.Fatal("project route lost unbound facts")
	}
}
