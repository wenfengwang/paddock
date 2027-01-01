// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"fmt"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	"go.paddockai.dev/agentsdk/types"
)

func checkModelTrace(t *testing.T, events []adapter.Event, want string) {
	t.Helper()
	groups := map[string]int{}
	streams := map[string]string{}
	var got []string
	for _, ev := range events {
		var id *string
		var index *int64
		var kind, key string
		switch e := ev.Data.(type) {
		case partial:
			id, index, kind, key = e.ModelMessageId, e.BlockIndex, e.Kind, e.MessageId
		case created:
			id, index, kind = e.ModelMessageId, e.BlockIndex, e.Message.Kind
			if streams[e.Message.Id] != "" {
				key = e.Message.Id
			}
		case modelStopped:
			n := groups[e.ModelMessageId]
			if n == 0 {
				t.Fatalf("stop before any block: %+v", e)
			}
			got = append(got, fmt.Sprintf("%s%d:%s", ev.ThreadID, n, e.StopReason))
			continue
		case runEnded:
			got = append(got, "run")
			continue
		default:
			continue
		}
		group, block := "-", "-"
		if id != nil {
			if *id == "" || strings.HasPrefix(*id, "msg_") {
				t.Fatalf("not an opaque instance id: %q", *id)
			}
			if groups[*id] == 0 {
				groups[*id] = len(groups) + 1
			}
			group = fmt.Sprint(groups[*id])
		}
		if index != nil {
			block = fmt.Sprint(*index)
		}
		row := ev.ThreadID + group + ":" + strings.TrimPrefix(kind, "assistant.") + "[" + block + "]"
		if _, delta := ev.Data.(partial); delta {
			if key == "" || streams[key] != "" && streams[key] != row {
				t.Fatalf("stream %q changed from %s to %s", key, streams[key], row)
			}
			streams[key] = row
			row = "+" + row
		} else if key != "" {
			if streams[key] != row {
				t.Fatalf("stream %q ended as %s, want %s", key, row, streams[key])
			}
			delete(streams, key)
			row = "=" + row
		}
		got = append(got, row)
	}
	if s := strings.Join(got, " "); s != want {
		t.Errorf("model trace:\n got %s\nwant %s", s, want)
	}
}

func modelTurn() traffic {
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	return tr
}

func (tr *traffic) stream(event string) {
	tr.recv(`{"type":"stream_event","api_message_id":"msg_repeat","event":` + event + `}`)
}

func (tr *traffic) textBlock(index int, text string) {
	tr.stream(fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text"}}`, index))
	tr.stream(fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%q}}`, index, text))
}

func (tr *traffic) modelLine(uuid, request, content, reason string) {
	tr.recv(fmt.Sprintf(`{"type":"assistant","uuid":%q,"request_id":%q,"message":{"id":"msg_repeat","content":[%s],"stop_reason":%q}}`, uuid, request, content, reason))
}

func (tr *traffic) playModelTurn(t *testing.T) []adapter.Event {
	t.Helper()
	tr.result("success", "m1")
	e := newEnv(t)
	e.process(*tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	return a.All()
}

const (
	modelStart = `{"type":"message_start","message":{"id":"msg_repeat"}}`
	modelEnd   = `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`
	sameText   = `{"type":"text","text":"same"}`
	readCall   = `{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}`
)

func TestModelMessageBlocks(t *testing.T) {
	tr := modelTurn()
	tr.stream(modelStart)
	tr.stream(`{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking"}}`)
	tr.modelLine("a0", "req", `{"type":"redacted_thinking"}`, "")
	tr.stream(`{"type":"content_block_stop","index":0}`)
	tr.textBlock(1, " ")
	tr.stream(`{"type":"content_block_stop","index":1}`)
	tr.textBlock(2, "same")
	tr.modelLine("a1", "req", sameText, "")
	tr.stream(`{"type":"content_block_stop","index":2}`)
	tr.stream(`{"type":"content_block_start","index":3,"content_block":` + readCall + `}`)
	tr.modelLine("a2", "req", readCall, "")
	tr.stream(`{"type":"content_block_stop","index":3}`)
	tr.recv(`{"type":"user","uuid":"r1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`)
	tr.textBlock(4, "same")
	tr.modelLine("a3", "req", sameText, "")
	tr.stream(`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
	tr.stream(`{"type":"message_stop"}`)
	tr.stream(modelStart)
	tr.stream(`{"type":"content_block_start","index":0,"content_block":` + readCall + `}`)
	tr.modelLine("a4", "req", readCall, "")
	tr.recv(`{"type":"user","uuid":"r2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`)
	tr.stream(modelEnd)
	events := tr.playModelTurn(t)
	checkModelTrace(t, events, "+main1:text[1] +main1:text[2] =main1:text[2] main1:tool_call[3] main-:tool_result[-] +main1:text[4] =main1:text[4] main1:tool_use main2:tool_call[0] main-:tool_result[-] main2:end_turn run")
	for _, ev := range events {
		if m, ok := ev.Data.(created); ok && m.Message.Kind == string(types.KindAssistantToolResult) && m.Message.GetReplyTo().GetMessageId() != "toolu_1" {
			t.Fatalf("wrong tool link: %+v", m.Message)
		}
	}
}

func TestModelMessageRetryAndFallback(t *testing.T) {
	tr := modelTurn()
	tr.stream(modelStart)
	tr.textBlock(0, "same")
	tr.modelLine("a", "req1", sameText, "")
	tr.stream(`{"type":"content_block_stop","index":0}`)
	tr.textBlock(1, "partial")
	tr.stream(`{"type":"content_block_stop","index":1}`)
	tr.recv(`{"type":"stream_event","api_message_id":"msg_repeat","event":{"type":"message_stop"},"abandoned_blocks":{"api_message_id":"msg_repeat","from_block_index":1}}`)
	tr.stream(modelEnd)
	tr.modelLine("b", "req2", sameText, "tool_use")
	tr.modelLine("c", "req2", sameText, "tool_use")
	tr.modelLine("d", "req2", readCall, "tool_use")
	tr.stream(modelStart)
	tr.textBlock(0, "partial")
	tr.recv(`{"type":"system","subtype":"api_retry","attempt":1,"error":"unknown"}`)
	tr.stream(modelEnd)
	tr.stream(modelStart)
	tr.textBlock(0, "same")
	tr.modelLine("e", "req3", sameText, "")
	tr.stream(modelEnd)
	checkModelTrace(t, tr.playModelTurn(t), "+main1:text[0] =main1:text[0] +main1:text[1] main2:text[-] main2:tool_use main2:text[-] main2:tool_call[-] +main3:text[0] +main4:text[0] =main4:text[0] main4:end_turn run")
}

func TestModelMessageEvidence(t *testing.T) {
	tr := modelTurn()
	tr.stream(modelEnd)
	tr.stream(modelStart)
	tr.stream(modelEnd)
	tr.stream(`{"type":"message_stop"}`)
	tr.stream(modelStart)
	tr.recv(`{"type":"stream_event","api_message_id":"different","event":{"type":"message_delta","delta":{"stop_reason":"wrong"}}}`)
	tr.recv(`{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"missing_id"}}}`)
	tr.stream(`{"type":"message_delta","delta":{"stop_reason":""}}`)
	tr.stream(`{"type":"message_delta","delta":{"stop_reason":"custom_reason"}}`)
	tr.stream(`{"type":"content_block_start","index":8,"content_block":{"type":"thinking"}}`)
	tr.stream(`{"type":"content_block_delta","index":8,"delta":{"type":"thinking_delta","thinking":"summary"}}`)
	tr.modelLine("a", "req1", `{"type":"thinking","thinking":"summary"}`, "other")
	tr.stream(modelEnd)
	tr.stream(modelEnd)
	tr.stream(`{"type":"message_stop"}`)
	tr.stream(modelStart)
	tr.textBlock(0, "same")
	tr.textBlock(1, "same")
	tr.modelLine("b", "req2", sameText, "")
	tr.stream(`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"other"}}`)
	tr.modelLine("c", "req2", readCall, "")
	tr.stream(`{"type":"message_stop"}`)
	tr.recv(`{"type":"assistant","uuid":"d","request_id":"req3","message":{"content":[{"type":"text","text":"unkeyed"}],"stop_reason":"unknown"}}`)
	tr.recv(`{"type":"assistant","uuid":"e","request_id":"req4","message":{"model":"<synthetic>","id":"msg_err","content":[{"type":"text","text":"error"}],"stop_reason":"stop_sequence"}}`)
	checkModelTrace(t, tr.playModelTurn(t), "+main1:reason[8] main1:custom_reason =main1:reason[8] +main2:text[0] +main2:text[1] main2:text[-] main2:tool_call[-] main-:text[-] main-:text[-] run")
}

func TestModelMessageMissingStream(t *testing.T) {
	tr := modelTurn()
	tr.modelLine("a", "", sameText, "end_turn")
	tr.modelLine("b", "", sameText, "end_turn")
	tr.modelLine("c", "req", sameText, "stop_sequence")
	tr.modelLine("d", "req", sameText, "stop_sequence")
	tr.recv(`{"type":"system","subtype":"status","status":"requesting"}`)
	tr.modelLine("e", "req", sameText, "end_turn")
	tr.modelLine("f", "req2", sameText, "max_tokens")
	checkModelTrace(t, tr.playModelTurn(t), "main-:text[-] main-:text[-] main1:text[-] main1:stop_sequence main1:text[-] main2:text[-] main2:end_turn main3:text[-] main3:max_tokens run")
}

func TestModelMessageTruncated(t *testing.T) {
	tr := modelTurn()
	tr.stream(modelStart)
	tr.textBlock(0, "same")
	tr.modelLine("a", "req", sameText, "")
	e := newEnv(t)
	e.process(tr, fakeharness.Invocation{ExitAtEnd: true})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	end := a.Wait("the turn's end", mainTurnEnded)
	if end.Data.(turnEnded).Summary != nil || failure(end).Type != types.ErrorHarnessFailed {
		t.Fatalf("unexpected turn end: %+v", end)
	}
	checkModelTrace(t, a.All(), "+main1:text[0] =main1:text[0]")
}

func TestModelMessageThreads(t *testing.T) {
	tr := modelTurn()
	tr.stream(modelStart)
	tr.textBlock(0, "same")
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"sub","tool_use_id":"spawn","task_type":"local_agent"}`)
	tr.recv(`{"type":"stream_event","agent_id":"sub","api_message_id":"msg_repeat","event":` + modelStart + `}`)
	tr.recv(`{"type":"stream_event","agent_id":"sub","api_message_id":"msg_repeat","event":{"type":"content_block_start","index":0,"content_block":{"type":"text"}}}`)
	tr.recv(`{"type":"stream_event","agent_id":"sub","api_message_id":"msg_repeat","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"same"}}}`)
	tr.recv(`{"type":"system","subtype":"api_retry","agent_id":"sub","attempt":1,"error":"unknown"}`)
	tr.recv(`{"type":"system","subtype":"api_retry","parent_tool_use_id":"unknown","attempt":1,"error":"unknown"}`)
	tr.recv(`{"type":"assistant","parent_tool_use_id":"spawn","request_id":"req","uuid":"a","message":{"id":"msg_repeat","content":[{"type":"text","text":"same"}],"stop_reason":"max_tokens"}}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"sub","patch":{"status":"completed"}}`)
	tr.recv(`{"type":"stream_event","parent_tool_use_id":"spawn","api_message_id":"msg_repeat","event":{"type":"message_delta","delta":{"stop_reason":"wrong"}}}`)
	tr.modelLine("b", "req", sameText, "")
	tr.stream(modelEnd)
	events := tr.playModelTurn(t)
	checkModelTrace(t, events, "+main1:text[0] +sub2:text[0] sub3:text[-] sub3:max_tokens =main1:text[0] main1:end_turn run")
	var retries []string
	for _, ev := range events {
		if err, ok := ev.Data.(errorRaised); ok && err.Retrying {
			retries = append(retries, ev.ThreadID)
		}
	}
	if len(retries) != 1 || retries[0] != "sub" {
		t.Errorf("retry threads = %v, want only sub", retries)
	}
}

func TestModelMessageRuns(t *testing.T) {
	tr := modelTurn()
	tr.sendUser("m2")
	tr.lifecycle("m2", "queued")
	for i := 1; i <= 2; i++ {
		if i == 2 {
			tr.init()
			tr.echo("m2")
			tr.stream(modelEnd)
		}
		tr.stream(modelStart)
		tr.textBlock(0, "same")
		tr.modelLine(fmt.Sprint(i), "req", sameText, "")
		if i == 2 {
			tr.stream(modelEnd)
		}
		tr.recv(fmt.Sprintf(`{"type":"result","subtype":"success","result":"same","user_message_uuids":["m%d"],"stop_reason":"end_turn"}`, i))
	}
	e := newEnv(t)
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("turn start", on[turnStarted](""))
	if err := a.Deliver(text("m2", "more")); err != nil {
		t.Fatal(err)
	}
	a.Wait("turn end", mainTurnEnded)
	checkModelTrace(t, a.All(), "+main1:text[0] =main1:text[0] run +main2:text[0] =main2:text[0] main2:end_turn run")
}

// The end of a stream has a message's whole usage, and is the only place that has any in the answers of some gateways.
func TestTheContextOfATurn(t *testing.T) {
	const (
		nothing = `{"input_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":0}`
		started = `{"input_tokens":3,"cache_read_input_tokens":1000,"cache_creation_input_tokens":200,"output_tokens":1}`
		ended   = `{"input_tokens":7,"cache_read_input_tokens":5000,"cache_creation_input_tokens":600,"output_tokens":40}`
	)
	for name, c := range map[string]struct {
		line, delta, child string
		want               int64
	}{
		"only at the end":           {line: nothing, delta: ended, want: 5647},
		"only there, all cached":    {line: nothing, delta: `{"cache_read_input_tokens":5000,"output_tokens":40}`, want: 5040},
		"only there, all written":   {line: nothing, delta: `{"cache_creation_input_tokens":600,"output_tokens":40}`, want: 640},
		"a delta with all of it":    {line: started, delta: ended, want: 5647},
		"a delta with the output":   {line: started, delta: `{"output_tokens":40}`, want: 1204},
		"a delta without any usage": {line: started, delta: `null`, want: 1204},
		"a subagent's delta":        {line: started, delta: `{"output_tokens":40}`, child: ended, want: 1204},
	} {
		t.Run(name, func(t *testing.T) {
			tr := modelTurn()
			tr.stream(modelStart)
			tr.textBlock(0, "same")
			tr.recv(`{"type":"assistant","uuid":"a","request_id":"req","message":{"id":"msg_repeat","usage":` + c.line + `,"content":[` + sameText + `]}}`)
			tr.stream(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + c.delta + `}`)
			if c.child != "" {
				tr.recv(`{"type":"system","subtype":"task_started","task_id":"sub","tool_use_id":"spawn","task_type":"local_agent"}`)
				tr.recv(`{"type":"stream_event","agent_id":"sub","api_message_id":"msg_sub","event":{"type":"message_start","message":{"id":"msg_sub"}}}`)
				tr.recv(`{"type":"stream_event","agent_id":"sub","api_message_id":"msg_sub","event":{"type":"message_delta","delta":{},"usage":` + c.child + `}}`)
			}
			for _, ev := range tr.playModelTurn(t) {
				if e, is := ev.Data.(turnEnded); is && ev.ThreadID == types.MainThreadID && e.GetSummary().GetContext().GetUsedTokens() != c.want {
					t.Errorf("the turn ends with %v, want %d tokens", e.GetSummary().GetContext(), c.want)
				}
			}
		})
	}
}
