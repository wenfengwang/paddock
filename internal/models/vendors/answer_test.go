// SPDX-License-Identifier: AGPL-3.0-only

package vendors

import (
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
)

func TestAnswer(t *testing.T) {
	data := func(events ...string) string { return "data: " + strings.Join(events, "\n\ndata: ") + "\n\n" }
	const start = `{"type":"message_start","message":{"usage":{"input_tokens":12,"cache_read_input_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":4,"ephemeral_1h_input_tokens":5},"output_tokens":1}}}`
	for _, c := range []struct {
		name, protocol, stream, report string
		want                           usage.Tokens
		ended, failed                  bool
	}{
		{"a delta with the output alone", Anthropic, data(start, `{"type":"message_delta","usage":{"output_tokens":7}}`), usage.ReportFinal,
			usage.Tokens{Input: 12, CacheRead: 30, CacheWrite: 9, Output: 7}, true, false},
		{"a delta that counts no input", Anthropic, data(start, `{"type":"message_delta","usage":{"input_tokens":0,"cache_read_input_tokens":0,"output_tokens":7}}`), usage.ReportFinal,
			usage.Tokens{Input: 12, CacheRead: 30, CacheWrite: 9, Output: 7}, true, false},
		{"a delta with all of it", Anthropic, data(`{"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
			`{"type":"message_delta","usage":{"input_tokens":3,"cache_creation_input_tokens":6,"output_tokens":7}}`), usage.ReportFinal,
			usage.Tokens{Input: 3, CacheWrite: 6, Output: 7}, true, false},
		{"compaction", Anthropic, data(start, `{"type":"message_delta","usage":{"output_tokens":7,"iterations":[{"type":"compaction","input_tokens":100,"output_tokens":50},{"type":"message","input_tokens":12,"output_tokens":7}]}}`), usage.ReportFinal,
			usage.Tokens{Input: 112, CacheRead: 30, CacheWrite: 9, Output: 57}, true, false},
		{"cut", Anthropic, data(start), usage.ReportPartial, usage.Tokens{Input: 12, CacheRead: 30, CacheWrite: 9, Output: 1}, false, false},
		{"an error", Anthropic, data(start, `{"type":"error","error":{"message":"overloaded"}}`, `{"type":"message_delta","usage":{"output_tokens":7}}`), usage.ReportPartial,
			usage.Tokens{Input: 12, CacheRead: 30, CacheWrite: 9, Output: 1}, true, true},
		{"cached input", OpenAI, data(`{"type":"response.created","response":{"usage":null}}`,
			`{"type":"response.completed","response":{"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":20,"cache_write_tokens":10},"output_tokens":7}}}`), usage.ReportFinal,
			usage.Tokens{Input: 20, CacheRead: 20, CacheWrite: 10, Output: 7}, true, false},
		{"a failure", OpenAI, data(`{"type":"response.failed","response":{"status":"failed","usage":{"input_tokens":5,"output_tokens":1}}}`), usage.ReportFinal,
			usage.Tokens{Input: 5, Output: 1}, true, true},
		{"no usage", OpenAI, data(`{"type":"response.incomplete","response":{"usage":null}}`), "", usage.Tokens{}, true, false},
		{"data over two lines", OpenAI, "event: x\r\ndata: {\"type\":\"response.completed\",\r\ndata: \"response\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\r\n\r\n", usage.ReportFinal,
			usage.Tokens{Input: 5, Output: 1}, true, false},
	} {
		for size := range len(c.stream) {
			a := Answer{Protocol: c.protocol}
			for rest := c.stream; rest != ""; {
				n := min(size+1, len(rest))
				a.Stream([]byte(rest[:n]), n == len(rest))
				rest = rest[n:]
			}
			if a.Tokens != c.want || a.Report != c.report || a.Ended != c.ended || a.Failed != c.failed || !a.Closed {
				t.Fatalf("%s in pieces of %d: %+v %q ended %v failed %v", c.name, size+1, a.Tokens, a.Report, a.Ended, a.Failed)
			}
		}
	}
}
