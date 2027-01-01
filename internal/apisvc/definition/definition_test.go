// SPDX-License-Identifier: AGPL-3.0-only

package definition

import (
	"fmt"
	"strings"
	"testing"
)

func TestAnUnavailableModelNamesTheClosestOnes(t *testing.T) {
	catalog := []string{"claude-opus-5-6", "claude-sonnet-5-6", "gemini-4-neon", "gpt-5.5", "gpt-6.3-astra", "corp/claude-opus-5-5"}
	for model, want := range map[string]string{
		"gpt-9":           `model "gpt-9" is not available to this agent. Models: gpt-5.5, gpt-6.3-astra, claude-sonnet-5-6, gemini-4-neon, claude-opus-5-6, corp/claude-opus-5-5`,
		"opus":            `model "opus" is not available to this agent. Models: claude-opus-5-6, corp/claude-opus-5-5, gpt-5.5, gemini-4-neon, gpt-6.3-astra, claude-sonnet-5-6`,
		"Claude-Opus-5-5": `model "Claude-Opus-5-5" is not available to this agent. Models: corp/claude-opus-5-5, claude-opus-5-6, claude-sonnet-5-6, gpt-5.5, gemini-4-neon, gpt-6.3-astra`,
	} {
		if got := unavailable(model, catalog); got != want {
			t.Errorf("%s:\n got %s\nwant %s", model, got, want)
		}
	}
	if got, want := unavailable("gpt-9", nil), `model "gpt-9" is not available to this agent, and no other is: the developer has to add a model provider, in models.providers of the deployment's file or with paddock model-providers create.`; got != want {
		t.Errorf("with no model at all:\n got %s\nwant %s", got, want)
	}

	var many []string
	for i := range 33 {
		many = append(many, fmt.Sprintf("model-%02d", i))
	}
	got := unavailable("model-32", many[:32])
	if named := strings.Count(got, "model-") - 1; named != maxNamed || !strings.HasSuffix(got, ", and 12 more") {
		t.Errorf("of 32 models %d are named: %s", named, got)
	}
	if got := unavailable("model-32", many[:maxNamed]); strings.Contains(got, "more") {
		t.Errorf("of %d models some are not named: %s", maxNamed, got)
	}
}
