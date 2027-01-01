// SPDX-License-Identifier: AGPL-3.0-only

// Package vendortest makes a vendor's streams for tests.
package vendortest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Says is a stream of one word.
func Says(protocol string) string {
	if protocol == "anthropic" {
		return messages("text", `{"type":"text","text":""}`, `{"type":"text_delta","text":"Done."}`)
	}
	return responses(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done."}]}`)
}

// Calls is a stream of one tool call.
func Calls(protocol, tool, id, input string) string {
	if protocol == "anthropic" {
		return messages("tool_use", fmt.Sprintf(`{"type":"tool_use","id":%q,"name":%q,"input":{}}`, id, tool), `{"type":"input_json_delta","partial_json":`+quoted(input)+`}`)
	}
	return responses(fmt.Sprintf(`{"type":"function_call","call_id":%q,"name":%q,"arguments":%s}`, id, tool, quoted(input)))
}

func quoted(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func messages(stop, block, delta string) string {
	if stop == "text" {
		stop = "end_turn"
	}
	return `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":12,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":` + block + `}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":` + delta + `}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"` + stop + `"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`
}

func responses(item string) string {
	return `event: response.created
data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","error":null,"usage":null}}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":` + item + `}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","error":null,"output":[` + item + `],"usage":{"input_tokens":12,"output_tokens":5}}}

`
}

// Vendor answers every conversation in the protocol of its path.
func Vendor() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocol := "openai"
		if strings.HasSuffix(r.URL.Path, "/v1/messages") {
			protocol = "anthropic"
		} else if !strings.HasSuffix(r.URL.Path, "/v1/responses") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, Says(protocol))
	})
}
