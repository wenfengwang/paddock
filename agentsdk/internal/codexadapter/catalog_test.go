// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"os"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// Codex is given no model catalog: a model it does not know runs on Codex's
// own fallback metadata, never on metadata written for another model
// (design/spec/811 section 3.2).
func TestCodexGetsNoModelCatalog(t *testing.T) {
	state := newScript().use(t)
	l := models(testLaunch(t), map[string]adapter.ModelInfo{
		"claude-opus-5-5": {Protocol: "anthropic", Efforts: types.Efforts, ContextWindow: 1_000_000, MaxOutputTokens: 128_000},
		"gemini-4-neon":   {Protocol: "openai", Efforts: []types.Effort{types.EffortLow}, ContextWindow: 1_048_576, MaxOutputTokens: 65_536},
	})
	a := open(t, l)
	a.runs()
	added := args(l)
	for k, v := range environment(l, &corev1.Config{}) {
		if os.Getenv(k) != v {
			added = append(added, k+"="+v)
		}
	}
	for _, line := range state.Received(t, 1) {
		added = append(added, string(line))
	}
	for _, s := range added {
		if strings.Contains(s, "model_catalog") || strings.Contains(s, "claude-opus-5-5") || strings.Contains(s, "gemini-4-neon") ||
			strings.Contains(s, "model_context_window") || strings.Contains(s, "model_max_output_tokens") {
			t.Fatalf("Codex is given model metadata: %q", s)
		}
	}
	if entries, _ := os.ReadDir(l.Home); len(entries) != 0 {
		t.Fatalf("the adapter wrote %v into CODEX_HOME", entries)
	}
}
