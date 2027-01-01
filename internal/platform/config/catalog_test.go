// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"slices"
	"strings"
	"testing"
)

func TestModelCatalog(t *testing.T) {
	const providers = "models:\n  providers: [{name: one, kind: gemini, api_key: private-test-value}]\n  catalog: "
	for _, tc := range []struct{ input, field string }{
		{`{m: {provider: missing}}`, "m.provider"},
		{`{m: {}, m: {}}`, "m: appears more than once"},
		{`{m: {provider: one, provider: two}}`, "m.provider: appears more than once"},
		{`{m: {context_window: -1}}`, "m.context_window"},
		{`{m: {max_input_tokens: 0}}`, "m.max_input_tokens"},
		{`{m: {max_output_tokens: 0}}`, "m.max_output_tokens"},
		{`{m: {non_streaming_max_output_tokens: 0}}`, "m.non_streaming_max_output_tokens"},
		{`{m: {non_streaming_max_output_tokens: 2, max_output_tokens: 1}}`, "m.non_streaming_max_output_tokens"},
		{`{m: {non_streaming_max_output_tokens: 1e5, max_output_tokens: 1000}}`, "m.non_streaming_max_output_tokens: exceeds"},
		{`{m: {non_streaming_max_output_tokens: 1001, max_output_tokens: 1.0e3}}`, "m.non_streaming_max_output_tokens: exceeds"},
		{`{m: {efforts: [low, high], default_effort: medium}}`, "m.default_effort"},
		{`{m: {efforts: [high, low]}}`, "m.efforts"},
		{`{m: {reasoning: false, efforts: [high]}}`, "m.reasoning"},
		{`{m: {reasoning: false, default_effort: high}}`, "m.reasoning"},
		{`{m: {speeds: [fast, fast]}}`, "m.speeds"},
		{`{m: {base_url: private-test-value}}`, "m.base_url"},
		{`{m: {context_window: private-test-value}}`, "m.context_window"},
		{`/path/to/catalog`, ""},
	} {
		path := "models.catalog"
		if tc.field != "" {
			path += "." + tc.field
		}
		if f, ps := Parse([]byte(providers+tc.input), 0); f != nil || !strings.Contains(ps.Error(), path) || strings.Contains(ps.Error(), "private-test-value") {
			t.Errorf("expected a redacted error on %s, got %v", tc.field, ps)
		}
	}
	for _, input := range []string{`{}`, `{model: {efforts: [], speeds: null}}`} {
		f, ps := Parse([]byte(providers+input), 0)
		if len(ps) > 0 || !slices.Contains(f.Warnings(RoleModels), WarningNoModelProvider) {
			t.Fatalf("an unbound instance must not offer models: %v", ps)
		}
	}
	if _, ps := Parse([]byte(providers+`{}`+strings.Repeat(" ", maxFileBytes)), 0); !strings.Contains(ps.Error(), "1048576") {
		t.Fatalf("oversized config: %v", ps)
	}
}
