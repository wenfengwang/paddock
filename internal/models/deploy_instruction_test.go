// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
)

func TestTranslatedOpenAIInstructions(t *testing.T) {
	x := newEnv(t)
	x.projects.put(vendors.Provider{Project: projectID, Name: "byok", Kind: vendors.OpenAI, BaseURL: x.openai.srv.URL,
		APIKey: "project-test-key", Models: []string{"gpt-5.5", "gpt-6.3-astra"}, Status: statusOK})
	for _, model := range []string{"gpt-5.5", "gpt-6.3-astra"} {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stream=%t", model, stream), func(t *testing.T) {
				c := translation{Path: "/v1/messages", Target: vendors.OpenAI, Status: http.StatusBadRequest, ContentType: "application/json",
					Response: `{"error":{"message":"relay refused the input"}}`, Body: fmt.Sprintf(`{
						"stream":%t,"max_tokens":128,
						"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=test;"},
							{"type":"text","text":"first"},{"type":"text","text":"second","cache_control":{"type":"ephemeral"}}],
						"messages":[
							{"role":"user","content":"question"},
							{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"Read","input":{}}]},
							{"role":"user","content":[
								{"type":"tool_result","tool_use_id":"toolu_01","content":[{"type":"text","text":"tool output","cache_control":{"type":"ephemeral"}}],"cache_control":{"type":"ephemeral"}},
								{"type":"text","text":"continue","cache_control":{"type":"ephemeral"}}
							]}
						]
					}`, stream)}
				wire := x.sendBothScopes(t, c, model)
				sameConversation(t, conversation(vendors.Anthropic, []byte(c.Body)), conversation(vendors.OpenAI, []byte(wire.Raw)))
				if wire.Get("input.0.role").Str != "developer" || texts(wire.Get("input.0.content")) != "firstsecond" ||
					wire.Get("input.2.call_id").Str != "toolu_01" || wire.Get("input.3.call_id").Str != "toolu_01" ||
					wire.Get("store").Type != gjson.False || strings.Contains(wire.Raw, `"cache_control"`) {
					t.Fatalf("unexpected Responses request: %s", wire.Raw)
				}
				want := 0
				if model == "gpt-6.3-astra" {
					for _, path := range []string{"input.0.content.1", "input.3.output.0", "input.4.content.0"} {
						if wire.Get(path+".prompt_cache_breakpoint.mode").Str != "explicit" {
							t.Errorf("missing breakpoint at %s: %s", path, wire.Raw)
						}
						want++
					}
				}
				if got := strings.Count(wire.Raw, `"prompt_cache_breakpoint"`); got != want {
					t.Errorf("got %d breakpoints, want %d", got, want)
				}
			})
		}
	}
}

func TestReplayOpenAIInstructions(t *testing.T) {
	e := newEnv(t)
	body := []byte(`{"model":"gpt-6.3-astra","input":[{"role":"system","content":[{"type":"input_text","text":"preserve native","prompt_cache_breakpoint":{"mode":"explicit"}}]}],"reasoning":{"effort":"none","type":"between_tools","max_tokens":2048}}`)
	e.openai.reply(http.StatusOK, "application/json", []byte(`{}`))
	e.do(http.MethodPost, "/v1/responses", nil, body)
	if string(e.openai.last(t).Body) != string(body) {
		t.Fatal("native request changed")
	}
	if calls := e.waitCalls(1); len(calls) != 1 || calls[0].Scope != usage.ScopeDeployment {
		t.Fatal("unexpected billing scope")
	}
}
