// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"encoding/json"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

const (
	randomBlock = `$({"type":"text","text":"$(hi||there)"}|{"type":"thinking","thinking":"$(hm|)"}|{"type":"toolCall","id":"%C","name":"$(bash|read|mcp__x__y|new)","arguments":$({"a":1}|null)}|{"type":"new"})`
	randomTexts = `$(|"x"|"y"|"x","y"|"y","x")`
	randomAsk   = `$({\"toolCallId\":\"%C\",\"questions\":[{\"id\":\"q\",\"prompt\":\"?\",\"options\":[{\"id\":\"a\",\"label\":\"A\"}]}]}|{\"toolCallId\":\"%c\",\"questions\":[{\"id\":\"q\",\"prompt\":\"?\"}]}|{\"toolCallId\":\"%C\",\"questions\":[]}|{|)`
)

var randomLines = []string{
	`{"type":"$(agent_start|turn_start|turn_end|agent_end|compaction_start|session_info_changed|new)"}`,
	`{"type":"message_start","message":{"role":"assistant","content":[],"stopReason":"pending","timestamp":$(5|5|6|%i|null)}}`,
	`{"type":"message_start","message":{"role":"assistant","timestamp":%n}}`,
	`{"type":"message_update","assistantMessageEvent":{"type":"$(text_delta|text_delta|thinking_delta|toolcall_delta|new)","contentIndex":$(0|0|1|-1|null),"delta":"$(t|t|)"}}`,
	`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"t"}}`,
	`{"type":"message_end","message":{"role":"assistant","content":[` + randomBlock + `,` + randomBlock + `],"stopReason":"$(stop|stop|toolUse|error|aborted|pending|new|)","errorMessage":"$(|overloaded)","usage":{"input":3,"totalTokens":$(0|9),"cost":$(null|{"total":0.5})},"timestamp":$(5|6|%n)}}`,
	`{"type":"message_end","message":{"role":"assistant","content":$("hi"|""|null|[]),"stopReason":"$(stop|)","timestamp":5}}`,
	`{"type":"$(message_start|message_start|message_end)","message":{"role":"$(user|user|user|system|custom)","content":$("x"|"y"|[{"type":"text","text":"$(x|y)"}]),"timestamp":5}}`,
	`{"type":"message_end","message":{"role":"toolResult","toolCallId":"%c","toolName":"$(bash|edit|new)","content":[{"type":"text","text":"out"}],"details":$(null|{"diff":"d"}|"d"),"isError":$(true|false)}}`,
	`{"type":"$(tool_execution_start|tool_execution_update|tool_execution_update|tool_execution_end)","toolCallId":"$(%c|%c|)","partialResult":$({"content":[{"type":"text","text":"out"}]}|null)}`,
	`{"type":"queue_update","steering":[` + randomTexts + `],"followUp":[]}`,
	`{"type":"queue_update","steering":[` + randomTexts + `]}`,
	`{"type":"agent_settled","aborted":$(false|false|true)}`,
	`{"type":"compaction_end","reason":"$(manual|threshold|overflow)","result":$(null|{"tokensBefore":900}|{}),"aborted":$(false|false|true)}`,
	`{"type":"$(auto_retry_start|auto_retry_start|auto_retry_end)","attempt":$(1|2),"errorMessage":"$(overloaded|)"}`,
	`{"type":"extension_ui_request","id":"d%i","method":"input","title":"paddock.ask_user","placeholder":"` + randomAsk + `"}`,
	`{"type":"extension_ui_request","id":"$(d%i|)","method":"$(select|confirm|input|editor|notify|setStatus)","title":"$(Title|)","message":"$(Hello|)"}`,
	`{"type":"extension_ui_request","id":"d%i","method":"notify","message":"MCP servers need attention:\n  $(a|b|gone): $(failed: exit 1|needs sign-in|connecting)\n$(  c: failed: no|)\nRun /mcp to fix."}`,
	`{"type":"response","$(id|x)":"$(1|%i|%n|)","success":$(true|false),"error":"no"}`,
	`$([]|null|"x"|5|{}|{"type":5}|{"type":"message_start"}|{"type":"message_end","message":null}|{"type":"message_update"}|{"type":"queue_update"}|{"type":"extension_ui_request"}|{"type":"response"}|{"type":"message_end","message":{"role":"toolResult"}})`,
}

func randomReply(request []byte) string {
	var r struct{ ID, Type string }
	_ = json.Unmarshal(request, &r)
	answer := `{"id":"` + r.ID + `","type":"response","command":"` + r.Type + `",`
	switch no := answer + `"success":false,"error":"$(no|)"}`; r.Type {
	case "prompt":
		return `$(` + answer + `"success":true,"data":{"disposition":"$(started|started|queued|handled)"}}|` + answer + `"success":true}|` + no + `)`
	case "compact":
		return `$(` + answer + `"success":true,"data":{"usage":{"input":7}}}|` + no + `)`
	case "get_state":
		return answer + `"success":true,"data":{"model":{"id":"m","contextWindow":100},"thinkingLevel":"$(off|high|new)"}}`
	default:
		return `$(` + answer + `"success":true,"data":$({}|null)}|` + answer + `"success":true,"data":{}}|` + no + `)`
	}
}

func TestRandomLines(t *testing.T) {
	adaptertest.Random{Capabilities: Capabilities(), Lines: randomLines, Reply: randomReply, Thread: "main", Task: "%c",
		Ignore: []string{"add up to", "completes stream", "changed thread or kind", " completes a "},
		Open: func(t *testing.T, c adaptercore.HarnessConfig) adaptertest.Fed {
			a := &Adapter{session: "s", settings: &corev1.Config{}, down: map[string]string{}, run: newRun(),
				private: adaptercore.NewPrivateDir(nil), launch: adaptercore.Launch{Launch: adapter.Launch{Home: t.TempDir(), WorkDir: t.TempDir()}}}
			c.Interrupt, c.Gone = a.interrupt, a.gone
			if err := a.Run(c); err != nil {
				t.Fatal(err)
			}
			return adaptertest.Fed{Adapter: a, Holder: &a.Harness, Handle: a.handle}
		}}.Run(t)
}
