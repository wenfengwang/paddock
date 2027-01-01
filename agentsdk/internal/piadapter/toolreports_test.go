// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

// TestFixtureToolReports replays Pi 1.6.1 running read, bash, write and edit
// for real, against an endpoint that scripted the calls: a result's report is
// its details, whole and unchanged, and a tool that reports no details has
// none.
func TestFixtureToolReports(t *testing.T) {
	env := newPiEnv(t)
	path, err := filepath.Abs(filepath.Join("testdata", "tool-reports.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := env.open(t, fakeharness.Invocation{Traffic: path})
	if err := a.StartTurn(userMsg("m1", "Read util.go, list src, then write and edit notes.txt.")); err != nil {
		t.Fatal(err)
	}
	type result struct {
		Tool, Output string
		IsError      bool
		Report       *structpb.Value
	}
	events := untilTurnEnded(t, a)
	stops := ofType[modelStopped](events)
	if len(stops) != 4 || len(ofType[*corev1.SessionRunEndedData](events)) != 0 {
		t.Fatalf("want four model stops and no run results: %+v", stops)
	}
	seen := map[string]bool{}
	for i, reason := range []string{"toolUse", "toolUse", "toolUse", "stop"} {
		s := stops[i]
		if s.StopReason != reason || s.ModelMessageId == "" || seen[s.ModelMessageId] {
			t.Fatalf("model stops = %+v", stops)
		}
		seen[s.ModelMessageId] = true
	}
	got := map[string]result{}
	calls := map[string]struct{ group, index int }{
		"toolu_01PiRead": {0, 1}, "toolu_01PiBash": {0, 2}, "toolu_01PiWrite": {1, 0}, "toolu_01PiEdit": {2, 0},
	}
	for _, m := range ofType[created](events) {
		if m.Message.GetToolCall() != nil {
			want, ok := calls[m.Message.Id]
			if !ok {
				t.Fatalf("unexpected tool call %q", m.Message.Id)
			}
			checkModelBlock(t, m.ModelMessageId, m.BlockIndex, stops[want.group].ModelMessageId, int64(want.index))
			delete(calls, m.Message.Id)
		}
		r := m.Message.GetToolResult()
		if r == nil {
			continue
		}
		if m.ModelMessageId != nil || m.BlockIndex != nil || m.Message.GetReplyTo().GetMessageId()+"/result" != m.Message.Id {
			t.Errorf("unexpected tool result links: %+v", m)
		}
		got[m.Message.Id] = result{r.Tool, r.Output.GetStringValue(), r.IsError, r.Report}
	}
	if len(calls) > 0 {
		t.Errorf("missing tool calls: %v", calls)
	}
	want := map[string]result{
		"toolu_01PiRead/result":  {Tool: "file_read", Output: "package src\n\nfunc C() {}\n"},
		"toolu_01PiBash/result":  {Tool: "shell", Output: "util.go\n"},
		"toolu_01PiWrite/result": {Tool: "file_write", Output: "Successfully wrote to notes.txt"},
		"toolu_01PiEdit/result": {Tool: "file_edit", Output: "Successfully replaced 1 block(s) in notes.txt.",
			Report: adaptercore.Value(json.RawMessage(`{"diff":" 1 alpha\n-2 beta\n+2 gamma","patch":"--- notes.txt\n+++ notes.txt\n@@ -1,2 +1,2 @@\n alpha\n-beta\n+gamma\n","firstChangedLine":2}`))},
	}
	if len(got) != len(want) {
		t.Fatalf("results %v, want %v", got, want)
	}
	for id, w := range want {
		g := got[id]
		if g.Tool != w.Tool || g.Output != w.Output || g.IsError || !proto.Equal(g.Report, w.Report) {
			t.Errorf("%s = %+v (report %s), want %+v (report %s)", id, g, g.Report, w, w.Report)
		}
	}
}
