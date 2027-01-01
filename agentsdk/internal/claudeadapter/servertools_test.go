// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

// TestFixtureServerTools replays Claude Code 2.1.352 passing on server tool
// blocks from an endpoint that answered with a failed web_search, a failed
// web_fetch and a successful web_search: a result whose content is the
// API's error object is an error, with that object as its output.
func TestFixtureServerTools(t *testing.T) {
	e := newEnv(t)
	e.invs = append(e.invs, fakeharness.Invocation{Traffic: fixture(t, "server-tools")})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "Search the web for paddock.")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	checkModelTrace(t, a.All(), "main1:tool_call[0] main1:tool_result[1] main1:tool_call[2] main1:tool_result[3] main1:tool_call[4] main1:tool_result[5] +main1:text[6] =main1:text[6] main1:end_turn run")
	calls, results := map[string]string{}, map[string]*corev1.ToolResultContent{}
	for _, m := range adaptertest.OfType[created](a.All()) {
		if call := m.Message.GetToolCall(); call != nil {
			calls[m.Message.Id] = call.Tool + "/" + call.RawName
		}
		if r := m.Message.GetToolResult(); r != nil {
			results[m.Message.GetReplyTo().GetMessageId()] = r
		}
	}
	for _, tt := range []struct {
		call, tool string
		isError    bool
		output     string
	}{
		{"srvtoolu_01fakeSearchFailed", "web_search/web_search", true, `{"type":"web_search_tool_result_error","error_code":"max_uses_exceeded"}`},
		{"srvtoolu_01fakeFetchFailed", "web_fetch/web_fetch", true, `{"type":"web_fetch_tool_result_error","error_code":"url_not_accessible"}`},
		{"srvtoolu_01fakeSearchOk", "web_search/web_search", false, `[{"type":"web_search_result","title":"Paddock docs","url":"https://docs.paddockai.dev/","encrypted_content":"Eo8BCioIAhgBIiQ","page_age":null}]`},
	} {
		r, ok := results[tt.call]
		if calls[tt.call] != tt.tool || !ok {
			t.Errorf("%s: call %q, result %v", tt.call, calls[tt.call], ok)
			continue
		}
		if r.IsError != tt.isError || raw(r.Output) != sorted(tt.output) {
			t.Errorf("%s: isError %v, output %s; want %v, %s", tt.call, r.IsError, r.Output, tt.isError, tt.output)
		}
	}
}
