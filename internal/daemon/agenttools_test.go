// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type toolAnswer struct {
	text    string
	refused bool
}

func (a toolAnswer) String() string {
	if a.refused {
		return "refused: " + a.text
	}
	return a.text
}

func answerOf(t *testing.T, r mcpReply) toolAnswer {
	t.Helper()
	res, refused := toolResult(t, r)
	content := res["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content %v", content)
	}
	return toolAnswer{content[0].(map[string]any)["text"].(string), refused}
}

func useTool(t *testing.T, ts *adapter.ToolServer, name string, args any) toolAnswer {
	t.Helper()
	return answerOf(t, mcpCall(t, ts.URL, ts.Token, "tools/call", map[string]any{"name": name, "arguments": args}))
}

func (e *env) useToolLater(ts *adapter.ToolServer, name string, args any) func() (toolAnswer, bool) {
	got := make(chan mcpReply, 1)
	go func() {
		r, _ := mcpDo(ts.URL, ts.Token, "tools/call", map[string]any{"name": name, "arguments": args})
		got <- r
	}()
	return func() (toolAnswer, bool) {
		select {
		case r := <-got:
			return answerOf(e.t, r), true
		default:
			return toolAnswer{}, false
		}
	}
}

func TestTheToolsOfTheSpec(t *testing.T) {
	spec, err := os.ReadFile("../../design/spec/351-agent-directory.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(spec), "\n## 11. ")
	_, block, _ := strings.Cut(section, "```text\n")
	block, _, _ = strings.Cut(block, "```")
	want := map[string]string{}
	for tool := range strings.SplitSeq(strings.TrimSpace(block), "\n\n") {
		head, text, _ := strings.Cut(tool, "\n")
		want[head] = strings.ReplaceAll(strings.TrimPrefix(text, "  "), "\n  ", "\n")
	}
	if len(want) != 2 {
		t.Fatalf("section 11 of design/spec/351 describes %d tools", len(want))
	}
	e := toolEnv(t)
	a, _ := e.running("ses_1")
	ts := a.Launch.ToolServer
	list := mcpCall(t, ts.URL, ts.Token, "tools/list", nil).body["result"].(map[string]any)["tools"].([]any)
	got := map[string]string{}
	for _, l := range list {
		tool := l.(map[string]any)
		schema := tool["inputSchema"].(map[string]any)
		var args []string
		for _, name := range schema["required"].([]any) {
			args = append(args, name.(string))
		}
		for name := range schema["properties"].(map[string]any) {
			if !slices.Contains(args, name) {
				args = append(args, name+"?")
			}
		}
		got[fmt.Sprintf("%s(%s)", tool["name"], strings.Join(args, ", "))] = tool["description"].(string)
	}
	for head, text := range want {
		if got[head] != text {
			t.Errorf("%s\n got %q\nwant %q", head, got[head], text)
		}
	}
	if len(got) != len(want) {
		t.Errorf("tools %v", got)
	}
}

func TestSessionSend(t *testing.T) {
	e := toolEnv(t)
	a, _ := e.running("ses_1")
	ts := a.Launch.ToolServer
	turn := e.gw.MainTurn("ses_1").GetTurnId()
	args := map[string]any{"name": "pr-57", "text": "Look at it, and send what you find to ses_1."}
	if got := useTool(t, ts, "session_send", args); got.String() != "ses_pr-57" {
		t.Errorf("session_send: %v", got)
	}
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	args["name"] = "ses_2"
	if got := useTool(t, ts, "session_send", args); got.String() != "ses_2" {
		t.Errorf("session_send after the turn: %v", got)
	}
	sent := e.gw.SessionSends()
	if len(sent) != 2 || sent[0].GetEventId() == sent[1].GetEventId() {
		t.Fatalf("sent %v", sent)
	}
	for i, want := range []*linkv1.SendToSessionRequest{{TurnId: &turn, Target: "pr-57"}, {Target: "ses_2"}} {
		if s := sent[i]; !ids.Valid("evt", s.GetEventId()) || s.GetSessionId() != "ses_1" || s.GetTurnId() != want.GetTurnId() || s.GetTarget() != want.GetTarget() || s.GetText() != args["text"] {
			t.Errorf("sent %v", s)
		}
	}
	e.gw.RefuseTools("there is no session ses_3")
	if got := useTool(t, ts, "session_send", args); got.String() != "refused: there is no session ses_3" {
		t.Errorf("a session that does not exist: %v", got)
	}
	e.gw.DeleteSession("ses_1")
	e.gw.Wait(a.Closed)
	if got := useTool(t, ts, "session_send", args); got.String() != "refused: this daemon does not run the session ses_1" || len(e.gw.SessionSends()) != 3 {
		t.Errorf("a deleted session: %v", got)
	}
}

func (f *fakeFunctions) Outcomes(_ context.Context, reruns []*linkv1.InboxRunRef) (lines []string) {
	for _, r := range reruns {
		lines = append(lines, fmt.Sprintf("%06d ok in run %d of %s", r.GetNumber(), r.GetRun(), r.GetName()))
	}
	return lines
}

func TestInboxRerun(t *testing.T) {
	e, f := newInboxEnv(t)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	ts := a.Launch.ToolServer
	e.gw.RerunNext(inboxEvent(3), inboxEvent(5))
	if got := useTool(t, ts, "inbox_rerun", map[string]any{"name": "github"}); got.String() != "000003 ok in run 1 of github\n000005 ok in run 1 of github" {
		t.Errorf("every failed event: %v", got)
	}
	e.until("events", f.had("limits 60000", "run 3", "run 5"))
	e.gw.RerunNext(inboxEvent(4))
	if got := useTool(t, ts, "inbox_rerun", map[string]any{"name": "github", "event": 4}); got.String() != "000004 ok in run 1 of github" {
		t.Errorf("one event: %v", got)
	}
	e.gw.RefuseTools("there is no inbox entry gitub. Entries: github")
	if got := useTool(t, ts, "inbox_rerun", map[string]any{"name": "gitub", "event": nil}); got.String() != "refused: there is no inbox entry gitub. Entries: github" {
		t.Errorf("an unknown entry: %v", got)
	}
	asked := e.gw.InboxReruns()
	if len(asked) != 3 || asked[0].GetRequestId() == asked[1].GetRequestId() {
		t.Fatalf("asked %v", asked)
	}
	for i, want := range []*linkv1.RerunInboxRequest{{Name: "github"}, {Name: "github", Number: 4}, {Name: "gitub"}} {
		if r := asked[i]; !ids.Valid("req", r.GetRequestId()) || r.GetSessionId() != "ses_1" || r.GetName() != want.GetName() || r.GetNumber() != want.GetNumber() {
			t.Errorf("asked %v", r)
		}
	}
}

func TestWhatTheToolsTake(t *testing.T) {
	e := toolEnv(t)
	a, _ := e.running("ses_1")
	ts := a.Launch.ToolServer
	const (
		send  = "refused: session_send takes name, the name or the id of a conversation, and text, the message"
		rerun = "refused: inbox_rerun takes name, the name of an inbox entry, and, to run only one of its events, event, the event's number, such as 3"
	)
	for _, tc := range []struct {
		tool string
		args any
		want string
	}{
		{"session_send", nil, send},
		{"session_send", map[string]any{"name": "a"}, send},
		{"session_send", map[string]any{"name": "", "text": "b"}, send},
		{"session_send", map[string]any{"name": "a", "text": 1}, send},
		{"session_send", map[string]any{"name": "a", "text": "b", "id": "1"}, send},
		{"inbox_rerun", map[string]any{}, rerun},
		{"inbox_rerun", map[string]any{"name": "github", "event": 0}, rerun},
		{"inbox_rerun", map[string]any{"name": "github", "event": "000003"}, rerun},
		{"inbox_rerun", map[string]any{"name": "github", "number": 3}, rerun},
	} {
		if got := useTool(t, ts, tc.tool, tc.args); got.String() != tc.want {
			t.Errorf("%s with %v: %v", tc.tool, tc.args, got)
		}
	}
	if len(e.gw.SessionSends())+len(e.gw.InboxReruns()) != 0 {
		t.Error("a wrong call reached the gateway")
	}
}

func TestAToolAsksUntilTheGatewayAnswers(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.gw.SetDown(true)
	answer := e.useToolLater(a.Launch.ToolServer, "session_send", map[string]any{"name": "pr-57", "text": "Look at it."})
	e.gw.Wait(func() bool {
		e.clk.Advance(minute / 60)
		return len(e.gw.SessionSends()) >= 3
	})
	e.comesBack()
	var got toolAnswer
	e.gw.Wait(func() (ok bool) {
		e.clk.Advance(minute / 60)
		got, ok = answer()
		return ok
	})
	if got.String() != "ses_pr-57" {
		t.Errorf("session_send: %v", got)
	}
	for _, s := range e.gw.SessionSends() {
		if s.GetEventId() != e.gw.SessionSends()[0].GetEventId() {
			t.Errorf("another send: %v", s)
		}
	}
}

func TestAToolThatGetsNoAnswer(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.gw.SetDown(true)
	for _, tc := range []struct {
		tool  string
		args  any
		asked func() bool
	}{
		{"session_send", map[string]any{"name": "pr-57", "text": "Look at it."}, func() bool { return len(e.gw.SessionSends()) > 0 }},
		{"inbox_rerun", map[string]any{"name": "github"}, func() bool { return len(e.gw.InboxReruns()) > 0 }},
	} {
		answer := e.useToolLater(a.Launch.ToolServer, tc.tool, tc.args)
		e.gw.Wait(tc.asked)
		e.clk.Advance(SendWait - 1)
		if got, ok := answer(); ok {
			t.Errorf("%s gave up early: %v", tc.tool, got)
		}
		var got toolAnswer
		e.gw.Wait(func() (ok bool) {
			e.clk.Advance(1)
			got, ok = answer()
			return ok
		})
		if want := "refused: Paddock did not answer in time, and may have done it all the same. Look in ~/.paddock/status/ before you try again"; got.String() != want {
			t.Errorf("%s: %v", tc.tool, got)
		}
	}
}
