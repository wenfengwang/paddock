// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"testing"

	"github.com/wenfengwang/paddock/internal/corejson"
)

func TestToolCallItemCarriesReport(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_m", "msg_u1")
	report := `{"filenames":["README.md","src/app.go"],"mode":"files_with_matches","numFiles":2,"totalFiles":2}`
	b.ev("message.created", "main", "trn_m", `{"state":"complete","message":{"id":"call_1","kind":"assistant.tool_call","tool":"grep","rawName":"Grep","input":{"pattern":"needle"},"replyTo":null,"metadata":{}},"modelMessageId":"m1","blockIndex":0}`)
	b.ev("message.created", "main", "trn_m", `{"state":"complete","message":{"id":"call_1/result","kind":"assistant.tool_result","tool":"grep","output":"Found 2 files\nREADME.md\nsrc/app.go","isError":false,"report":`+report+`,"replyTo":{"turnId":"trn_m","messageId":"call_1"},"metadata":{}}}`)
	b.ev("message.created", "main", "trn_m", `{"state":"complete","message":{"id":"call_2","kind":"assistant.tool_call","tool":"shell","rawName":"bash","input":{},"replyTo":null,"metadata":{}}}`)
	b.ev("message.created", "main", "trn_m", `{"state":"complete","message":{"id":"call_2/result","kind":"assistant.tool_result","tool":"shell","output":"","isError":false,"replyTo":{"turnId":"trn_m","messageId":"call_2"},"metadata":{}}}`)
	b.ev("session.model_message.stopped", "main", "trn_m", `{"modelMessageId":"m1","stopReason":"tool_use"}`)
	f := b.fold()

	it, ok := findItem(f, "call_1")
	if !ok {
		t.Fatal("no item call_1")
	}
	call := it
	r := call.GetResult()
	if call.GetModelMessageId() != "m1" || call.BlockIndex == nil || call.GetBlockIndex() != 0 || r.ModelMessageId != nil || r.BlockIndex != nil || turnOf(t, f, "trn_m").ModelMessageStops["m1"] != "tool_use" {
		t.Fatalf("the result should not inherit the tool call's model block: %v", call)
	}
	got, err := corejson.Marshal(r.Message.GetToolResult().GetReport())
	if err != nil || string(got) != report || r.Message.GetToolResult().GetOutput().GetStringValue() != "Found 2 files\nREADME.md\nsrc/app.go" {
		t.Errorf("result = %v, report %s", r, got)
	}
	other, _ := findItem(f, "call_2")
	if got := other.GetResult().GetMessage().GetToolResult().GetReport(); got != nil {
		t.Errorf("shell result report = %v, want none", got)
	}
}
