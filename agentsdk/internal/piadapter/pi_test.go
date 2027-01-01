// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type (
	threadStarted  = *corev1.SessionThreadStartedData
	turnStarted    = *corev1.SessionTurnStartedData
	turnEnded      = *corev1.SessionTurnEndedData
	created        = *corev1.MessageCreatedData
	partial        = *corev1.MessagePartialData
	progress       = *corev1.MessageProgressData
	modelStopped   = *corev1.SessionModelMessageStoppedData
	errorRaised    = *corev1.SessionErrorRaisedData
	compacted      = *corev1.SessionContextCompactedData
	harnessChanged = *corev1.SessionHarnessChangedData
	harnessEmitted = *corev1.SessionHarnessEmittedData
)

func ofType[T proto.Message](evs []adapter.Event) []T { return adaptertest.OfType[T](evs) }

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return c
}

var userMsg = adaptertest.Text

func compactMessage(id string) adapter.Message {
	return adapter.Message{Message: &corev1.Message{Id: id, Kind: string(types.KindUserCompact)}}
}

// answerTo matches what became of a message.
func answerTo(id string) func(adapter.Event) bool {
	return func(ev adapter.Event) bool {
		d, is := ev.Data.(*corev1.MessageAcceptedData)
		return is && d.MessageId == id
	}
}

func turnEnds(ev adapter.Event) bool { return adaptertest.EndOf(ev) != "" }

func untilTurnEnded(t *testing.T, a *session) []adapter.Event {
	t.Helper()
	return a.Until("end of the turn", turnEnds)
}

// lastEnd is how the turn ended that evs end with.
func lastEnd(evs []adapter.Event) types.Outcome { return adaptertest.EndOf(evs[len(evs)-1]) }

// closed ends Pi, and returns all that it reported.
func closed(t *testing.T, a *session) []adapter.Event {
	t.Helper()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	return a.All()
}

// turn is one that Pi completes.
func turn() (tr traffic) {
	tr.prompt()
	tr.runStart()
	tr.reply(2000, "ok")
	tr.settled(false)
	return tr
}

// runs is a process of Pi with a model.
func runs(t *testing.T, provider, id string, window int64, tr traffic) fakeharness.Invocation {
	t.Helper()
	inv := invocation(t, tr)
	inv.Answers = map[string]json.RawMessage{"get_state": json.RawMessage(fmt.Sprintf(`{"model":{"provider":%q,"id":%q,"contextWindow":%d}}`, provider, id, window))}
	return inv
}

func checkModelBlock(t *testing.T, id *string, index *int64, wantID string, wantIndex int64) {
	t.Helper()
	if id == nil || index == nil {
		t.Fatalf("missing model block, want %q at %d", wantID, wantIndex)
	}
	if *id != wantID || *index != wantIndex {
		t.Errorf("model block %q at %d, want %q at %d", *id, *index, wantID, wantIndex)
	}
}

func replayTurn(t *testing.T, lines ...string) []adapter.Event {
	t.Helper()
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.recv(lines...)
	tr.settled(false)
	a, _ := newPiEnv(t).open(t, invocation(t, tr))
	a.give("m1")
	return untilTurnEnded(t, a)
}

func TestTurnTranslation(t *testing.T) {
	evs := replayTurn(t,
		// Two assistant messages in the same millisecond (A.3 bug 19).
		`{"type":"message_start","message":{"role":"assistant","content":[],"timestamp":5000}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","contentIndex":0,"delta":"hmm"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":1,"delta":"Let me look."}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"Let me look."},{"type":"toolCall","id":"call-1","name":"bash","arguments":{"command":"ls"}}],"stopReason":"toolUse","usage":{"input":10,"output":3,"cacheRead":2,"cacheWrite":1,"totalTokens":16,"cost":{"total":0.5}},"timestamp":5000}}`,
		`{"type":"tool_execution_start","toolCallId":"call-1","toolName":"bash","args":{"command":"ls"}}`,
		`{"type":"tool_execution_update","toolCallId":"call-1","toolName":"bash","partialResult":{"content":[{"type":"text","text":"a.txt"}]}}`,
		`{"type":"tool_execution_end","toolCallId":"call-1","toolName":"bash","isError":false}`,
		`{"type":"message_start","message":{"role":"toolResult","toolCallId":"call-1","toolName":"bash","content":[{"type":"text","text":"a.txt"}],"timestamp":5000}}`,
		`{"type":"message_end","message":{"role":"toolResult","toolCallId":"call-1","toolName":"bash","content":[{"type":"text","text":"a.txt"}],"isError":false,"timestamp":5000}}`,
		`{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":10,"errorMessage":"529 overloaded"}`,
		`{"type":"auto_retry_start","attempt":2,"maxAttempts":3,"delayMs":10,"errorMessage":"terminated"}`,
		`{"type":"compaction_end","reason":"threshold","result":{"tokensBefore":900,"estimatedTokensAfter":100},"aborted":false,"willRetry":false}`,
		`{"type":"message_start","message":{"role":"assistant","content":[],"timestamp":5000}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"Done."}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Done."}],"stopReason":"stop","usage":{"input":20,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":21,"cost":{"total":0.25}},"timestamp":5000}}`,
		`{"type":"session_info_changed","name":"x"}`,
	)
	var ids []string
	kinds := map[string]types.Kind{}
	deltas := ofType[partial](evs)
	for _, m := range ofType[created](evs) {
		kind := types.Kind(m.Message.Kind)
		ids = append(ids, m.Message.Id)
		kinds[m.Message.Id] = kind
		if kind != types.KindAssistantToolCall && kind != types.KindAssistantToolResult && !slices.ContainsFunc(deltas, func(d partial) bool { return d.MessageId == m.Message.Id }) {
			t.Errorf("message %s completes no stream", m.Message.Id)
		}
	}
	want := []string{"assistant-5000-0", "assistant-5000-1", "call-1", "call-1/result", "assistant-5000.1-0"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("message ids %v, want %v", ids, want)
	}
	if kinds["assistant-5000-0"] != types.KindAssistantReason || kinds["assistant-5000-1"] != types.KindAssistantText ||
		kinds["assistant-5000.1-0"] != types.KindAssistantText {
		t.Errorf("kinds %v", kinds)
	}
	stops := ofType[modelStopped](evs)
	if len(stops) != 2 || stops[0].StopReason != "toolUse" || stops[1].StopReason != "stop" ||
		stops[0].ModelMessageId == "" || stops[1].ModelMessageId == "" || stops[0].ModelMessageId == stops[1].ModelMessageId {
		t.Fatalf("model message stops = %+v", stops)
	}
	for i, m := range ofType[created](evs) {
		if m.Message.GetToolResult() != nil {
			if m.ModelMessageId != nil || m.BlockIndex != nil {
				t.Errorf("tool result %s inherited a model block", m.Message.Id)
			}
			continue
		}
		stop, index := stops[0], int64(i)
		if i == 4 {
			stop, index = stops[1], 0
		}
		checkModelBlock(t, m.ModelMessageId, m.BlockIndex, stop.ModelMessageId, index)
		if c := m.Message.GetAssistantText(); c != nil && c.Phase != nil {
			t.Errorf("%s content %v, want no phase", m.Message.Id, c)
		}
	}
	for _, m := range ofType[created](evs) {
		switch m.Message.Id {
		case "call-1":
			if c := m.Message.GetToolCall(); c.GetTool() != "shell" || c.RawName != "bash" || c.Input.GetStructValue().GetFields()["command"].GetStringValue() != "ls" {
				t.Errorf("tool call content %v", m.Message)
			}
		case "call-1/result":
			if m.Message.GetReplyTo().GetMessageId() != "call-1" || m.Message.GetToolResult().GetOutput().GetStringValue() != "a.txt" {
				t.Errorf("tool result %v", m.Message)
			}
		}
	}
	if len(deltas) != 3 || deltas[0].Kind != string(types.KindAssistantReason) || deltas[2].MessageId != "assistant-5000.1-0" {
		t.Fatalf("deltas %+v", deltas)
	}
	checkModelBlock(t, deltas[0].ModelMessageId, deltas[0].BlockIndex, stops[0].ModelMessageId, 0)
	checkModelBlock(t, deltas[1].ModelMessageId, deltas[1].BlockIndex, stops[0].ModelMessageId, 1)
	checkModelBlock(t, deltas[2].ModelMessageId, deltas[2].BlockIndex, stops[1].ModelMessageId, 0)
	if p := ofType[progress](evs); len(p) != 1 || p[0].CallId != "call-1" || p[0].Text != "a.txt" {
		t.Errorf("tool progress %+v", p)
	}
	if e := ofType[errorRaised](evs); len(e) != 2 || !e[0].Retrying || e[0].Type != string(types.ErrorHarnessFailed) ||
		e[0].HttpStatus != nil || e[0].Attempt == nil || *e[0].Attempt != 1 ||
		!e[1].Retrying || e[1].Type != string(types.ErrorHarnessFailed) || e[1].HttpStatus != nil {
		t.Errorf("error raised %+v", e)
	}
	if c := ofType[compacted](evs); len(c) != 1 || c[0].Trigger != string(types.CompactAuto) || *c[0].TokensBefore != 900 || c[0].TokensAfter != nil {
		t.Errorf("compacted %+v", c)
	}
	if h := ofType[harnessEmitted](evs); len(h) != 1 || h[0].RawType != "session_info_changed" {
		t.Errorf("harness emitted %+v", h)
	}
	ended := ofType[turnEnded](evs)[0]
	s := ended.Summary
	if ended.Outcome != "completed" || !proto.Equal(s.Usage, &corev1.Usage{InputTokens: 30, OutputTokens: 4, CacheReadTokens: 2, CacheWriteTokens: 1}) ||
		*s.CostUsd != 0.75 || *s.RoundTrips != 2 || *s.StopReason != "stop" || s.DurationMs != nil {
		t.Errorf("TurnEnded %+v", ended)
	}
}

func TestAbortDuringRetryDoesNotReuseTheRetry(t *testing.T) {
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.recv(`{"type":"message_start","message":{"role":"assistant","timestamp":3}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"temporary","timestamp":3}}`,
		`{"type":"auto_retry_start","attempt":1,"errorMessage":"temporary"}`)
	tr.settled(true)
	a, _ := newPiEnv(t).open(t, invocation(t, tr))
	a.give("m1")
	evs := untilTurnEnded(t, a)
	errs := ofType[errorRaised](evs)
	failed := adaptertest.Failures(evs)
	if len(errs) != 1 || !errs[0].Retrying || len(failed) != 1 || failed[0].Message != "Pi aborted the run without a stop." {
		t.Fatalf("abort after a retry: %v, %v", errs, failed)
	}
}

func TestModelMessageRetries(t *testing.T) {
	var tr traffic
	for range 2 {
		tr.prompt()
		tr.runStart()
		tr.recv(
			`{"type":"message_start","message":{"role":"assistant","timestamp":7,"stopReason":"pending","responseId":"msg_repeat"}}`,
			`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":2,"delta":"same"}}`,
			`{"type":"message_end","message":{"role":"assistant","timestamp":7,"responseId":"msg_repeat","content":[],"stopReason":"error","errorMessage":"connection lost"}}`,
			`{"type":"auto_retry_start","attempt":1,"errorMessage":"connection lost"}`,
			`{"type":"message_start","message":{"role":"assistant","timestamp":7,"stopReason":"pending"}}`,
			`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":2,"delta":"same"}}`,
			`{"type":"message_end","message":{"role":"assistant","timestamp":7,"responseId":"msg_repeat","content":[{"type":"thinking","thinking":""},{"type":"unknown"},{"type":"text","text":"same"}],"stopReason":"stop","rawStopReason":"end_turn"}}`,
		)
		tr.settled(false)
	}
	a, _ := newPiEnv(t).open(t, invocation(t, tr))
	seen := map[string]bool{}
	for _, id := range []string{"u1", "u2"} {
		a.give(id)
		evs := untilTurnEnded(t, a)
		deltas, msgs, stops := ofType[partial](evs), ofType[created](evs), ofType[modelStopped](evs)
		if len(deltas) != 2 || len(msgs) != 1 || len(stops) != 2 || stops[0].StopReason != "error" || stops[1].StopReason != "stop" {
			t.Fatalf("retry events = %+v", evs)
		}
		for i, s := range stops {
			if s.ModelMessageId == "" || s.ModelMessageId == "msg_repeat" || seen[s.ModelMessageId] {
				t.Fatalf("bad or reused model message: %+v", s)
			}
			seen[s.ModelMessageId] = true
			checkModelBlock(t, deltas[i].ModelMessageId, deltas[i].BlockIndex, s.ModelMessageId, 2)
		}
		checkModelBlock(t, msgs[0].ModelMessageId, msgs[0].BlockIndex, stops[1].ModelMessageId, 2)
		if msgs[0].Message.Id != deltas[1].MessageId || deltas[0].MessageId == deltas[1].MessageId {
			t.Errorf("retry stream mismatch: %+v, %+v", deltas, msgs)
		}
		end := ofType[turnEnded](evs)[0]
		if end.Outcome != "completed" || end.Summary.StopReason == nil || *end.Summary.StopReason != "stop" || end.Summary.RoundTrips == nil || *end.Summary.RoundTrips != 2 {
			t.Errorf("retry turn end = %+v", end)
		}
	}
}

func TestModelMessageStopsNeedEvidence(t *testing.T) {
	evs := replayTurn(t,
		`{"type":"message_end","message":{"role":"assistant","timestamp":1,"content":[{"type":"text","text":"a"}],"rawStopReason":"end_turn"}}`,
		`{"type":"message_end","message":{"role":"assistant","timestamp":2,"content":[{"type":"text","text":"b"}],"stopReason":"pending"}}`,
		`{"type":"message_end","message":{"role":"assistant","timestamp":3,"content":[{"type":"text","text":"c"}],"stopReason":" "}}`,
		`{"type":"message_end","message":{"role":"assistant","timestamp":4,"content":[],"stopReason":"stop"}}`,
		`{"type":"message_end","message":{"role":"assistant","timestamp":5,"content":"d","stopReason":"newReason"}}`,
	)
	msgs, stops := ofType[created](evs), ofType[modelStopped](evs)
	if len(msgs) != 4 || len(stops) != 1 || stops[0].StopReason != "newReason" {
		t.Fatalf("unstreamed events = %+v", evs)
	}
	for _, m := range msgs[:3] {
		if m.ModelMessageId == nil || m.BlockIndex == nil || *m.BlockIndex != 0 || m.Message.GetAssistantText() == nil {
			t.Errorf("unexpected model facts: %v", m)
		}
	}
	if m := msgs[3]; m.ModelMessageId == nil || *m.ModelMessageId != stops[0].ModelMessageId || m.BlockIndex != nil || m.Message.GetAssistantText().GetText() != "d" {
		t.Errorf("string content facts: %v", m)
	}
}

func TestModelMessageMissingFields(t *testing.T) {
	evs := replayTurn(t,
		`{"type":"message_start","message":{"role":"assistant"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"a"}}`,
		`{"type":"message_end","message":{"role":"assistant","content":"a","stopReason":"stop"}}`,
		`{"type":"message_start","message":{"role":"assistant","timestamp":7}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"b"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":-1,"delta":"b"}}`,
		`{"type":"message_end","message":{"role":"assistant","timestamp":7,"content":[{"type":"text","text":"b"}],"stopReason":"stop"}}`,
		`{"type":"message_start","message":{"role":"assistant","timestamp":null}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"c"}}`,
		`{"type":"message_end","message":{"role":"assistant","timestamp":null,"content":[{"type":"text","text":"c"}],"stopReason":"stop"}}`,
	)
	deltas, msgs, stops := ofType[partial](evs), ofType[created](evs), ofType[modelStopped](evs)
	if len(deltas) != 2 || len(msgs) != 3 || len(stops) != 3 || deltas[0].MessageId == deltas[1].MessageId ||
		slices.ContainsFunc(deltas, func(d partial) bool { return d.MessageId == msgs[1].Message.Id }) {
		t.Fatalf("missing fields lost or duplicated output: %+v", evs)
	}
	for i, m := range msgs {
		checkModelBlock(t, m.ModelMessageId, m.BlockIndex, stops[i].ModelMessageId, 0)
	}
	for i, pos := range []int{0, 2} {
		checkModelBlock(t, deltas[i].ModelMessageId, deltas[i].BlockIndex, stops[pos].ModelMessageId, 0)
		if msgs[pos].Message.Id != deltas[i].MessageId {
			t.Errorf("unmatched stream for message %s", msgs[pos].Message.Id)
		}
	}
}

// What Pi says that has no event of its own goes on as it is. A turn without a count has no summary.
func TestWhatPiSaysBesides(t *testing.T) {
	evs := replayTurn(t,
		`{"type":"message_end","message":{"role":"custom","content":[{"type":"text","text":"note"}],"timestamp":2}}`,
		`{"type":"compaction_end","reason":"threshold","aborted":true,"willRetry":false}`,
		`{"type":"compaction_end","reason":"threshold","aborted":false,"willRetry":false,"errorMessage":"no"}`,
	)
	var raw []string
	for _, e := range ofType[harnessEmitted](evs) {
		raw = append(raw, e.RawType)
	}
	if want := []string{"message_end", "compaction_end", "compaction_end"}; !slices.Equal(raw, want) || len(ofType[compacted](evs)) != 0 {
		t.Errorf("Pi's own lines are %q, want %q", raw, want)
	}
	if ended := ofType[turnEnded](evs); len(ended) != 1 || ended[0].Summary != nil {
		t.Errorf("the turn ended %v, want one end without a summary", ended)
	}
}

// A steer is taken when its own text enters the run.
func TestASteerIsTakenWithItsText(t *testing.T) {
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.steer("s1", "also this")
	tr.recv(`{"type":"message_start","message":{"role":"user","content":[{"type":"text","text":"from an extension"}],"timestamp":1400}}`)
	tr.reply(1450, "before")
	tr.steerTaken("also this")
	tr.settled(false)
	a, _ := newPiEnv(t).open(t, invocation(t, tr))
	a.give("m1")
	if err := a.Deliver(userMsg("m2", "also this")); err != nil {
		t.Fatal(err)
	}
	evs := untilTurnEnded(t, a)
	before := slices.IndexFunc(evs, func(ev adapter.Event) bool { _, is := ev.Data.(created); return is })
	if taken := slices.IndexFunc(evs, answerTo("m2")); before < 0 || taken < before {
		t.Errorf("the steer was taken at %d, and Pi's message before it came at %d", taken, before)
	}
}

func TestTruncatedModelMessage(t *testing.T) {
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.recv(
		`{"type":"message_start","message":{"role":"assistant","timestamp":3,"stopReason":"pending"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"partial"}}`,
	)
	inv := invocation(t, tr)
	inv.ExitAtEnd = true
	a, _ := newPiEnv(t).open(t, inv)
	if err := a.StartTurn(userMsg("u", "go")); err != nil {
		t.Fatal(err)
	}
	evs := untilTurnEnded(t, a)
	deltas := ofType[partial](evs)
	if len(deltas) != 1 || deltas[0].ModelMessageId == nil || deltas[0].BlockIndex == nil || *deltas[0].BlockIndex != 0 ||
		len(ofType[created](evs)) != 0 || len(ofType[modelStopped](evs)) != 0 || len(adaptertest.Failures(evs)) != 1 || ofType[turnEnded](evs)[0].Summary != nil {
		t.Fatalf("truncated events = %+v", evs)
	}
}

func TestCompactEndsWhenPiExitsAfterTheCommand(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.send(`{"id":"k1","type":"compact"}`)
	inv := invocation(t, tr)
	inv.ExitAtEnd = true
	a, _ := env.open(t, inv)
	if err := a.Compact(compactMessage("c1")); err != nil {
		t.Fatal(err)
	}
	evs := untilTurnEnded(t, a)
	ended := adaptertest.Failures(evs)
	if len(ended) != 1 || ended[0].Type != types.ErrorHarnessFailed || !strings.HasPrefix(ended[0].Message, "Pi ended: exit status 0") || ofType[turnEnded](evs)[0].Summary != nil {
		t.Errorf("turn ends %+v, want failed with harness_failed, how Pi exited and no summary", ended)
	}
}

func TestCompact(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.send(`{"id":"k1","type":"compact"}`)
	tr.recv(`{"type":"compaction_start","reason":"manual"}`,
		`{"type":"compaction_end","reason":"manual","result":`+compactResult+`,"aborted":false,"willRetry":false}`,
		`{"id":"k1","type":"response","command":"compact","success":true,"data":`+compactResult+`}`)
	tr.send(`{"id":"k2","type":"compact"}`)
	tr.recv(`{"type":"compaction_start","reason":"manual"}`,
		`{"id":"k2","type":"response","command":"compact","success":false,"error":"429 rate limit exceeded"}`)
	a, state := env.open(t, invocation(t, tr))
	compact := func(id string) []adapter.Event {
		if err := a.Compact(compactMessage(id)); err != nil {
			t.Fatal(err)
		}
		return untilTurnEnded(t, a)
	}
	evs := compact("c1")
	if c := ofType[compacted](evs); len(c) != 1 || c[0].Trigger != string(types.CompactManual) || *c[0].TokensBefore != 2340 {
		t.Errorf("compacted %+v", c)
	}
	ended := ofType[turnEnded](evs)[0]
	if s := ended.Summary; ended.Outcome != "completed" || !proto.Equal(s.Usage, &corev1.Usage{InputTokens: 2000, OutputTokens: 300, CacheReadTokens: 10}) || s.CostUsd == nil || *s.CostUsd != 0.02 {
		t.Errorf("TurnEnded %+v", ended)
	}
	evs = compact("c2")
	if failed := adaptertest.Failures(evs); len(failed) != 1 || failed[0] != (types.TurnError{Type: types.ErrorHarnessFailed, Message: "429 rate limit exceeded"}) {
		t.Errorf("TurnFailed %+v", failed)
	}
	if e := ofType[errorRaised](evs); len(e) != 1 || e[0].Retrying || e[0].Type != string(types.ErrorHarnessFailed) ||
		e[0].Message != "429 rate limit exceeded" || e[0].HttpStatus != nil {
		t.Errorf("error raised %+v", e)
	}
	for _, raw := range state.Received(t, 1) {
		var m map[string]any
		json.Unmarshal(raw, &m)
		if m["type"] == "compact" && len(m) != 2 {
			t.Errorf("compact command %v carries more than its id", m)
		}
	}
}

func TestFailedTurn(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.recv(`{"type":"message_start","message":{"role":"assistant","content":[],"timestamp":3}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"401 invalid x-api-key","timestamp":3}}`)
	tr.settled(false)
	a, _ := env.open(t, invocation(t, tr))
	a.give("m1")
	evs := untilTurnEnded(t, a)
	if failed := adaptertest.Failures(evs); len(failed) != 1 || failed[0] != (types.TurnError{Type: types.ErrorHarnessFailed, Message: "401 invalid x-api-key"}) {
		t.Fatalf("TurnFailed %+v", failed)
	}
	errs := ofType[errorRaised](evs)
	if len(errs) != 1 || errs[0].Type != string(types.ErrorHarnessFailed) || errs[0].Message != "401 invalid x-api-key" ||
		errs[0].Retrying || errs[0].HttpStatus != nil {
		t.Fatalf("ErrorRaised %+v", errs)
	}
}

func TestHandledPromptEndsTheTurn(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.send(`{"id":"p1","type":"prompt"}`)
	tr.recv(`{"id":"p1","type":"response","command":"prompt","success":true,"data":{"disposition":"handled"}}`)
	a, _ := env.open(t, invocation(t, tr))
	notice := adapter.Message{Message: &corev1.Message{Id: "s", Kind: string(types.KindSystem),
		Content: &corev1.Message_System{System: &corev1.SystemContent{Text: "/cmd", Reason: "interrupted"}}}}
	if err := a.StartTurn(notice); err != nil {
		t.Fatal(err)
	}
	evs := untilTurnEnded(t, a)
	if st := ofType[turnStarted](evs); len(st) != 1 || st[0].GetOrigin() != string(types.OriginSystem) {
		t.Fatalf("TurnStarted %+v", st)
	}
	if lastEnd(evs) != types.OutcomeCompleted {
		t.Fatal("a handled prompt did not complete the turn")
	}
}

func TestProcessStart(t *testing.T) {
	env := newPiEnv(t)
	env.endpoint = &adapter.ModelEndpoint{BaseURL: "http://models.local", Models: map[string]adapter.ModelInfo{"m-1": {Protocol: "openai"}}}
	os.WriteFile(filepath.Join(env.home, "AGENTS.md"), []byte("home"), 0o644)
	os.WriteFile(filepath.Join(env.work, "CLAUDE.md"), []byte("work"), 0o644)
	a, state := env.openWith(t, adapter.Options{SystemPrompt: "Be brief."}, &corev1.Config{Model: ptr("m-1")}, fakeharness.Invocation{Answers: map[string]json.RawMessage{
		"get_state":         json.RawMessage(`{"model":{"id":"m-1","provider":"paddock","contextWindow":1000},"isCompacting":false,"autoCompactionEnabled":true}`),
		"get_session_stats": json.RawMessage(`{"contextUsage":{"tokens":250,"contextWindow":2000,"percent":12.5}}`)}})
	c := a.Live().Context
	if *c.UsedTokens != 250 || c.WindowTokens != 2000 || !*c.AutoCompact.Enabled || *c.AutoCompact.Running || c.AutoCompact.ThresholdTokens != nil || c.Breakdown != nil {
		t.Errorf("Context %+v", c)
	}
	var paths []string
	for _, f := range c.MemoryFiles.GetValues() {
		paths = append(paths, f.Path)
	}
	if want := []string{filepath.Join(env.home, "AGENTS.md"), filepath.Join(env.work, "CLAUDE.md")}; !reflect.DeepEqual(paths, want) {
		t.Errorf("memory files %v, want %v", paths, want)
	}
	info := state.Info(t, 1)
	args := strings.Join(info.Args, " ")
	if !strings.HasPrefix(args, "--mode rpc --session-id ") || !strings.Contains(args, "--provider paddock --model m-1 --system-prompt ") {
		t.Errorf("args %q", args)
	}
	data, err := os.ReadFile(info.Args[slices.Index(info.Args, "--system-prompt")+1])
	if err != nil || string(data) != "Be brief." {
		t.Errorf("system prompt file = %q, %v", data, err)
	}
	ext, err := os.ReadFile(info.Args[slices.Index(info.Args, "--extension")+1])
	if err != nil || !bytes.Equal(ext, askUserExtension) {
		t.Errorf("the --extension file does not hold the ask_user extension: %v", err)
	}
	if info.Env["PI_CODING_AGENT_DIR"] != env.home || info.Env["PI_OFFLINE"] != "1" || info.Env["PI_TELEMETRY"] != "0" {
		t.Error("Pi runs without a variable that the adapter sets")
	}
	if _, ok := info.Env["PI_CODING_AGENT_SESSION_DIR"]; ok {
		t.Error("PI_CODING_AGENT_SESSION_DIR is set")
	}
	if id := a.conversation(); id != "" {
		t.Errorf("Pi is in conversation %s before any turn", id)
	}
}

func TestInstructionFiles(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	work := filepath.Join(root, "a", "b")
	os.MkdirAll(home, 0o755)
	os.MkdirAll(work, 0o755)
	write := func(p string) { os.WriteFile(p, []byte("x"), 0o644) }
	write(filepath.Join(home, "AGENTS.md"))
	write(filepath.Join(home, "CLAUDE.md"))
	write(filepath.Join(root, "CLAUDE.md"))
	write(filepath.Join(root, "a", "AGENTS.MD"))
	write(filepath.Join(work, "AGENTS.md"))
	write(filepath.Join(work, "AGENTS.override.md"))
	var got []string
	for _, f := range memoryFiles(home, work).Values {
		got = append(got, f.Path)
	}
	want := []string{filepath.Join(home, "AGENTS.md"), filepath.Join(root, "CLAUDE.md"), filepath.Join(root, "a", "AGENTS.MD"), filepath.Join(work, "AGENTS.override.md")}
	if !slices.Equal(got[len(got)-3:], want[1:]) || got[0] != want[0] {
		t.Errorf("instructionFiles = %v, want %v (ancestors above the temp dir may add more)", got, want)
	}
}

// Another model takes a new process. One that Pi does not run in the end stays refused, and Pi stays on the one that it
// chose.
func TestSetModel(t *testing.T) {
	env := newPiEnv(t)
	a, state := env.open(t, runs(t, "anthropic", "start", 0, nil), runs(t, "anthropic", "live-1", 500, nil),
		runs(t, "anthropic", "live-1", 500, nil), runs(t, "anthropic", "live-1", 500, nil))
	started := func(n int, model string) {
		t.Helper()
		if got := state.Invocations(t); got != n {
			t.Fatalf("%d processes, want %d", got, n)
		}
		if args := strings.Join(state.Info(t, n).Args, " "); !strings.Contains(args, "--model "+model) {
			t.Errorf("args of process %d: %q", n, args)
		}
	}
	if m := a.Live().GetModel(); m != "start" {
		t.Fatalf("Pi runs %q", m)
	}
	if err := a.SetModel("anthropic/live-1"); err != nil {
		t.Fatal(err)
	}
	started(2, "anthropic/live-1")
	for range 2 {
		if no := a.Set(func(now *corev1.Config) { now.Model = ptr("other") })["model"]; no == nil || !strings.Contains(no.Error(), "other") {
			t.Errorf("a model that Pi does not run is refused with %v", no)
		}
		started(3, "other")
	}
	if m := a.Live().GetModel(); m != "live-1" {
		t.Errorf("after a refused model Pi runs %q", m)
	}
	if err := a.SetModel("anthropic/live-1"); err != nil {
		t.Fatal(err)
	}
	started(4, "anthropic/live-1")
}

// The model of the first process is verified, too.
func TestSetModelWithoutProcess(t *testing.T) {
	env := newPiEnv(t)
	a, state := env.open(t, runs(t, "anthropic", "fallback", 0, nil), runs(t, "anthropic", "good", 0, nil))
	if err := a.SetModel("bad"); err == nil {
		t.Fatal("a model that Pi refused was taken")
	}
	if m := a.Live().GetModel(); m != "fallback" {
		t.Errorf("after a refused model Pi runs %q", m)
	}
	if err := a.SetModel("good"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(state.Info(t, 2).Args, " "), "--model good") {
		t.Errorf("args %v", state.Info(t, 2).Args)
	}
	a.Wait("change of the model", func(ev adapter.Event) bool {
		h, ok := ev.Data.(harnessChanged)
		return ok && h.Sections.GetModel() == "good"
	})
}

// A model set during a turn is verified when the next process starts. That Pi refuses it then is no error of the
// conversation.
func TestSetModelDuringTurn(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.steer("s1", "go on")
	tr.steerTaken("go on")
	tr.reply(2000, "ok")
	tr.settled(false)
	a, state := env.open(t, invocation(t, tr), runs(t, "anthropic", "fallback", 0, nil))
	a.give("m1")
	if err := a.SetModel("other"); err != nil {
		t.Fatal(err)
	}
	if n := state.Invocations(t); n != 1 {
		t.Errorf("%d processes during the turn, want 1", n)
	}
	if err := a.Deliver(userMsg("m2", "go on")); err != nil {
		t.Fatal(err)
	}
	untilTurnEnded(t, a)
	if no := a.runs()["model"]; no == nil || !strings.Contains(no.Error(), "other") {
		t.Errorf("the model is refused with %v", no)
	}
	if m := a.Live().GetModel(); m != "fallback" {
		t.Fatalf("Pi runs %q", m)
	}
	if !strings.Contains(strings.Join(state.Info(t, 2).Args, " "), "--model other") {
		t.Errorf("args %v", state.Info(t, 2).Args)
	}
	for _, e := range ofType[errorRaised](closed(t, a)) {
		t.Errorf("ErrorRaised %+v for the refused model", e)
	}
}

// StartTurn sends every message as one prompt, so acceptance is all or
// nothing, also when the prompt is handled at once.
func TestStartTurnOnePrompt(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.send(`{"id":"p1","type":"prompt"}`)
	tr.recv(`{"id":"p1","type":"response","command":"prompt","success":true,"data":{"disposition":"handled"}}`)
	a, state := env.open(t, invocation(t, tr))
	if err := a.StartTurn(userMsg("m1", "/cmd"), userMsg("m2", "second")); err != nil {
		t.Fatal(err)
	}
	untilTurnEnded(t, a)
	received := afterStart(state.Received(t, 1))
	if len(received) != 1 || !strings.Contains(string(received[0]), `"message":"/cmd\n\nsecond"`) {
		t.Errorf("sent %s", received)
	}
}

// A steer Pi queues after the run settled never enters the turn: Deliver
// withdraws it and refuses.
func TestDeliverAfterSettle(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.reply(2000, "ok")
	tr.steer("s1", "late")
	tr.settled(false)
	tr.send(`{"id":"c1","type":"clear_queue"}`)
	tr.recv(`{"type":"queue_update","steering":[],"followUp":[]}`,
		`{"id":"c1","type":"response","command":"clear_queue","success":true,"data":{"steering":["late"],"followUp":[]}}`)
	a, state := env.open(t, invocation(t, tr))
	a.give("m1")
	var refused *types.RefusedError
	if err := a.Deliver(userMsg("m2", "late")); !errors.As(err, &refused) {
		t.Fatalf("Deliver = %v, want a *RefusedError", err)
	}
	received := state.Received(t, 1)
	if !strings.Contains(string(received[len(received)-1]), `"clear_queue"`) {
		t.Errorf("no clear_queue; sent %s", received)
	}
}

// afterStart leaves out what the adapter asks before the first turn.
func afterStart(received []json.RawMessage) []json.RawMessage {
	i := slices.IndexFunc(received, func(raw json.RawMessage) bool { return strings.Contains(string(raw), `"type":"prompt"`) })
	return received[max(i, 0):]
}

// sent lists the types of the lines Pi has read from the first prompt on. The last line can be half
// written while a test looks.
func sent(t *testing.T, state fakeharness.State) []string {
	t.Helper()
	var types []string
	for _, raw := range afterStart(state.Received(t, 1)) {
		var l struct{ Type string }
		if json.Unmarshal(raw, &l) != nil {
			break
		}
		types = append(types, l.Type)
	}
	return types
}

func untilSent(t *testing.T, state fakeharness.State, typ string) {
	t.Helper()
	for end := time.Now().Add(time.Minute); !slices.Contains(sent(t, state), typ); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s; sent %v", typ, sent(t, state))
		}
	}
}

const cleared = `"type":"response","command":"clear_queue","success":true,"data":{"steering":[],"followUp":[]}}`

// A stop takes the steer that waits out of Pi's queue before it aborts the
// run, so that the message does not enter the conversation of the turn that
// ends.
func TestDeliverStopped(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.steer("s1", "late")
	tr.send(`{"type":"clear_queue"}`)
	tr.recv(`{"type":"queue_update","steering":[],"followUp":[]}`, `{`+cleared)
	tr.send(`{"type":"abort"}`)
	tr.settled(true)
	tr.send(`{"id":"c1","type":"clear_queue"}`)
	tr.recv(`{"id":"c1",` + cleared)
	a, state := env.open(t, invocation(t, tr))
	a.give("m1")
	if err := a.pi().Deliver(userMsg("m2", "late")); err != nil {
		t.Fatal(err)
	}
	untilSent(t, state, "steer")
	a.StopTurn()
	if ended := untilTurnEnded(t, a); lastEnd(ended) != types.OutcomeStopped {
		t.Errorf("the turn ended %+v, want stopped", ended[len(ended)-1])
	}
	var refused *types.RefusedError
	if err := a.Wait("answer to m2", answerTo("m2")).Err; !errors.As(err, &refused) {
		t.Errorf("the message was answered %v, want a *RefusedError", err)
	}
	if got, want := sent(t, state), []string{"prompt", "steer", "clear_queue", "abort", "clear_queue"}; !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
}

// deliverLarge gives Pi a message that takes a while to write, and does not wait for the answer.
func deliverLarge(t *testing.T, a *session) {
	t.Helper()
	late := userMsg("m2", "late")
	late.Files = []types.Attachment{{Path: "/w/a.png", MediaType: "image/png", Data: make([]byte, 3<<20)}}
	if err := a.pi().Deliver(late); err != nil {
		t.Fatal(err)
	}
}

// A stop that finds a steer on its way asks Pi for nothing until Pi has
// answered that steer, because Pi can take a steer after the clear_queue
// that was meant for it. Meanwhile the turn takes no other message. The
// script answers the steer only after the test's get_state.
func TestStopWaitsForTheSteerOnItsWay(t *testing.T) {
	queued := []string{`{"type":"queue_update","steering":["late"],"followUp":[]}`,
		`{"id":"s1","type":"response","command":"steer","success":true,"data":{"disposition":"queued"}}`}
	for _, tc := range []struct {
		name   string
		answer func(*traffic)
		want   []string
	}{
		{"queued", func(tr *traffic) {
			tr.recv(queued...)
			tr.send(`{"type":"clear_queue"}`)
			tr.recv(`{"type":"queue_update","steering":[],"followUp":[]}`, `{`+cleared)
			tr.send(`{"type":"abort"}`)
			tr.settled(true)
			tr.send(`{"id":"c1","type":"clear_queue"}`)
			tr.recv(`{"id":"c1",` + cleared)
		}, []string{"clear_queue", "abort", "clear_queue"}},
		{"refused", func(tr *traffic) {
			tr.recv(`{"id":"s1","type":"response","command":"steer","success":false,"error":"no"}`)
			tr.send(`{"type":"abort"}`)
			tr.settled(true)
		}, []string{"abort"}},
		{"the run ends first", func(tr *traffic) {
			tr.settled(false)
			tr.recv(queued...)
			tr.send(`{"id":"c1","type":"clear_queue"}`)
			tr.recv(`{"id":"c1",` + cleared)
		}, []string{"clear_queue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPiEnv(t)
			env.stopGrace = time.Minute
			var tr traffic
			tr.prompt()
			tr.runStart()
			tr.send(`{"id":"s1","type":"steer"}`)
			tr.send(`{"id":"g1","type":"get_state"}`)
			tr.recv(`{"id":"g1","type":"response","command":"get_state","success":true,"data":{}}`)
			tc.answer(&tr)
			a, state := env.open(t, invocation(t, tr))
			a.give("m1")
			deliverLarge(t, a)
			a.StopTurn()
			var refused *types.RefusedError
			if err := a.Deliver(userMsg("m3", "later")); !errors.As(err, &refused) {
				t.Errorf("Deliver behind the stop = %v, want a *RefusedError", err)
			}
			untilSent(t, state, "steer")
			if _, err := a.pi().state(ctx(t)); err != nil {
				t.Fatal(err)
			}
			if ended := untilTurnEnded(t, a); lastEnd(ended) != types.OutcomeStopped {
				t.Errorf("the turn ended %+v, want stopped", ended[len(ended)-1])
			}
			if err := a.Wait("answer to m2", answerTo("m2")).Err; !errors.As(err, &refused) {
				t.Errorf("the message was answered %v, want a *RefusedError", err)
			}
			if got, want := sent(t, state), append([]string{"prompt", "steer", "get_state"}, tc.want...); !slices.Equal(got, want) {
				t.Errorf("sent %v, want %v", got, want)
			}
		})
	}
}

// A Pi that does not answer the steer is ended by the stop's grace.
func TestStopEndsAPiThatDoesNotAnswerASteer(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.prompt()
	tr.runStart()
	a, state := env.open(t, invocation(t, tr))
	a.give("m1")
	deliverLarge(t, a)
	pi := a.pi().Process
	a.StopTurn()
	if ended := untilTurnEnded(t, a); lastEnd(ended) != types.OutcomeStopped {
		t.Errorf("the turn ended %+v, want stopped", ended[len(ended)-1])
	}
	select {
	case <-pi.Done():
	case <-time.After(time.Minute):
		t.Fatal("the process still runs")
	}
	if a.Wait("answer to m2", answerTo("m2")).Err == nil {
		t.Error("a message was taken that Pi did not answer")
	}
	if got := sent(t, state); slices.Contains(got, "clear_queue") || slices.Contains(got, "abort") {
		t.Errorf("sent %v before the steer's answer", got)
	}
}

func TestSetEnvConflicts(t *testing.T) {
	a, _ := newPiEnv(t).open(t)
	for _, key := range []string{"PI_OFFLINE", "PI_CODING_AGENT_SESSION_DIR"} {
		if err := a.SetEnv(map[string]string{key: "2"}); err == nil {
			t.Errorf("the settings gave Pi its %s, which the adapter sets", key)
		}
	}
	if err := a.SetEnv(map[string]string{"PADDOCK_PI_TEST": "2"}); err != nil {
		t.Fatal(err)
	}
	if e := a.Env(); e["PADDOCK_PI_TEST"] != "2" || e["PI_OFFLINE"] != "1" {
		t.Errorf("Pi has PADDOCK_PI_TEST %q and PI_OFFLINE %q", e["PADDOCK_PI_TEST"], e["PI_OFFLINE"])
	}
	if err := a.SetEnv(nil); err != nil {
		t.Fatal(err)
	}
	if v, has := a.Env()["PADDOCK_PI_TEST"]; has {
		t.Errorf("a variable that the settings gave up stayed: %q", v)
	}
}

func TestConfigRestartsWhenQuiet(t *testing.T) {
	env := newPiEnv(t)
	a, state := env.open(t, invocation(t, turn()), invocation(t, turn()))
	a.give("m1")
	untilTurnEnded(t, a)
	if refused := a.Set(func(now *corev1.Config) {
		now.McpServers = []*corev1.MCPServerConfig{{Name: "fs", Kind: string(types.MCPStdio), Command: "mcp-fs", Args: &corev1.StringList{Values: []string{"-v"}}, Enabled: true}}
		now.Env = map[string]string{"FOO": "1"}
	}); len(refused) > 0 {
		t.Fatalf("refused %v", refused)
	}
	a.give("m2")
	if evs := untilTurnEnded(t, a); len(ofType[threadStarted](evs)) != 0 {
		t.Error("the same session was announced again after a restart")
	}
	if state.Info(t, 1).Args[3] != state.Info(t, 2).Args[3] {
		t.Error("the restarted process opened another session")
	}
	if v := a.Env()["FOO"]; v != "1" {
		t.Errorf("FOO is %q", v)
	}
	servers := a.Live().McpServers.Values
	if len(servers) != 1 || servers[0].Name != "fs" || servers[0].GetCommand() != "mcp-fs" || servers[0].State != string(types.MCPLoaded) || servers[0].Tools != nil {
		t.Fatalf("servers %+v", servers)
	}
}

func TestConfigWaitsForTheTurn(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.prompt()
	tr.runStart()
	inv := invocation(t, tr)
	inv.HangAfter = &fakeharness.Hang{Lines: 5, OnInterrupt: fakeharness.OnInterruptHonor}
	a, state := env.open(t, inv)
	a.give("m1")
	a.Set(func(now *corev1.Config) {
		now.Skills = []*corev1.SkillConfig{{Name: "s", Files: map[string][]byte{"SKILL.md": []byte("x")}, Enabled: true}}
	})
	if len(state.LivePIDs(t)) != 1 || state.Invocations(t) != 1 {
		t.Fatal("a running turn's process was closed for a config change")
	}
}

func TestMCPFiles(t *testing.T) {
	env := newPiEnv(t)
	os.MkdirAll(filepath.Join(env.work, ".pi"), 0o755)
	os.WriteFile(filepath.Join(env.home, "mcp.json"), []byte(`{"mcpServers":{"a":{"url":"https://x","headers":{"h":"1"}},"b":{"command":"b"}},"autoEnableCodemode":false}`), 0o644)
	os.WriteFile(filepath.Join(env.work, ".pi", "mcp.json"), []byte(`{"mcpServers":{"a":{"enabled":false}}}`), 0o644)
	a, _ := env.open(t)
	servers := a.Live().McpServers.Values
	if len(servers) != 2 || servers[0].State != string(types.MCPDisabled) || servers[0].GetKind() != string(types.MCPHTTP) || servers[0].GetScope() != string(types.ScopeHome) {
		t.Fatalf("servers %+v", servers)
	}
	refused := a.Set(func(now *corev1.Config) {
		now.McpServers = []*corev1.MCPServerConfig{{Name: "a", Kind: string(types.MCPHTTP), Url: "https://x", Enabled: true}, {Name: "c", Kind: "sse", Url: "x", Enabled: true}}
	})
	if len(refused) != 1 || refused["mcpServers.c"] == nil {
		t.Errorf("refused %v, want the server that talks sse", refused)
	}
	servers = a.Live().McpServers.Values
	if len(servers) != 2 || servers[0].State != string(types.MCPLoaded) || servers[1].Name != "b" {
		t.Fatalf("after changes %+v", servers)
	}
	data, _ := os.ReadFile(filepath.Join(env.home, "mcp.json"))
	if !strings.Contains(string(data), "autoEnableCodemode") {
		t.Error("an unrelated setting was lost")
	}
}

func TestServersThatPiCouldNotReach(t *testing.T) {
	env := newPiEnv(t)
	if err := os.WriteFile(filepath.Join(env.home, "mcp.json"), []byte(`{"mcpServers":{"docs":{"command":"node","args":["/no/such.js"]},"mail":{"url":"https://mail.example.com/mcp"},"notes":{"url":"https://notes.example.com/mcp"},"old":{"command":"old","enabled":false}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	start := func(id string, says ...string) fakeharness.Invocation {
		var tr traffic
		tr.send(`{"id":"` + id + `","type":"get_state"}`)
		for _, s := range says {
			tr.recv(`{"type":"extension_ui_request","id":"ui-` + id + `","method":"notify","message":"` + s + `","notifyType":"warning"}`)
		}
		tr.recv(`{"id":"` + id + `","type":"response","command":"get_state","success":true,"data":{"model":{"id":"m-1","provider":"p","contextWindow":1000}}}`)
		return invocation(t, tr)
	}
	a, _ := env.open(t,
		start("g1", `MCP servers need attention:\n  config: /project/.pi/mcp.json: failed: not JSON\nRun /mcp to fix.`,
			`MCP servers need attention:\n  config: /project/.pi/mcp.json: not JSON\n  docs: failed: MCP connection closed: exit 1\nRun /mcp to fix.`,
			`MCP servers need attention:\n  mail: needs sign-in\nRun /mcp to fix.`),
		start("g2"))
	states := func(when string, want ...string) {
		t.Helper()
		var got []string
		for _, s := range a.Live().McpServers.Values {
			line := s.Name + " " + s.State
			if s.Error != nil {
				line += ": " + *s.Error
			}
			got = append(got, line)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	states("after Pi named them", "docs failed: MCP connection closed: exit 1", "mail failed: needs sign-in", "notes loaded", "old disabled")
	a.Set(func(now *corev1.Config) {
		now.McpServers = []*corev1.MCPServerConfig{{Name: "docs", Kind: string(types.MCPStdio), Command: "docs", Enabled: true}}
	})
	states("in a process that named none", "docs loaded", "mail loaded", "notes loaded", "old disabled")
	evs := closed(t, a)
	changed, passed := ofType[harnessChanged](evs), ofType[harnessEmitted](evs)
	if len(changed) != 2 || len(changed[1].Sections.GetMcpServers().GetValues()) != 4 || changed[1].Sections.McpServers.Values[0].State != string(types.MCPFailed) {
		t.Errorf("the changes reported are %+v, want two, the second still with the server of the first", changed)
	}
	said := func(i int) string { return passed[i].Raw.Fields["message"].GetStringValue() }
	if len(passed) != 2 || !strings.Contains(said(0), "failed: not JSON") || !strings.Contains(said(1), "json: not JSON") {
		t.Errorf("passed through: %+v, want both notices that say more than the names of servers", passed)
	}
}

func TestFailedPiCommandDoesNotExposeOutput(t *testing.T) {
	a, _ := newPiEnv(t).open(t, fakeharness.Invocation{ExitAtStart: &fakeharness.Exit{Code: 4, Stderr: "private-output"}}, fakeharness.Invocation{})
	err := a.Set(func(now *corev1.Config) { now.Plugins = []*corev1.PluginConfig{{Name: "tools", Enabled: true}} })["plugins.tools"]
	if err == nil || !strings.Contains(err.Error(), "exit status 4") || strings.Contains(err.Error(), "private-output") {
		t.Fatalf("command error: %v", err)
	}
}

// calls are the commands with which Pi was called beside its own processes.
func calls(t *testing.T, state fakeharness.State) (out []string) {
	t.Helper()
	for i := range state.Invocations(t) {
		if args := state.Info(t, i+1).Args; args[0] != "--mode" {
			out = append(out, strings.Join(args, " "))
		}
	}
	return out
}

func TestPlugins(t *testing.T) {
	env := newPiEnv(t)
	leaves := func(settings string) fakeharness.Invocation {
		from := filepath.Join(t.TempDir(), "settings.json")
		os.WriteFile(from, []byte(settings), 0o644)
		return fakeharness.Invocation{ExitAtEnd: true, Files: []fakeharness.File{{From: from, To: filepath.Join(env.home, "settings.json")}}}
	}
	src, process := "npm:@ex/tools@1.0.0", fakeharness.Invocation{}
	a, state := env.open(t, leaves(`{"packages":["`+src+`"],"theme":"dark"}`), process, process, process, leaves(`{"theme":"dark"}`), process)
	set := func(plugins ...*corev1.PluginConfig) []*corev1.LivePlugin {
		t.Helper()
		if refused := a.Set(func(now *corev1.Config) { now.Plugins = plugins }); len(refused) > 0 {
			t.Fatalf("refused %v", refused)
		}
		return a.Live().Plugins.Values
	}
	set(&corev1.PluginConfig{Name: "@ex/tools", Source: &src, Enabled: true})
	if got := calls(t, state); !slices.Equal(got, []string{"install " + src}) {
		t.Errorf("install args %v", got)
	}
	for _, on := range []bool{false, true} {
		if got := set(&corev1.PluginConfig{Name: "@ex/tools", Enabled: on}); len(got) != 1 || got[0].Name != "@ex/tools" || got[0].Enabled != on || got[0].GetSource() != src {
			t.Errorf("a plugin that is to be on: %t is %+v", on, got)
		}
	}
	if got := set(); len(got) != 0 {
		t.Errorf("a plugin that the settings gave up is still there: %+v", got)
	}
	if got := calls(t, state); !slices.Equal(got, []string{"install " + src, "remove " + src}) {
		t.Errorf("remove args %v", got)
	}
}

// openPi opens Pi by the adapter's own contract.
func (e piEnv) openPi(t *testing.T, now, last *corev1.Config) (*Adapter, adapter.Refused) {
	t.Helper()
	a, refused, err := Open(ctx(t), e.launch(), adapter.Options{Report: func(adapter.Event) {}}, now, last)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a, refused
}

// An entry of the settings switches what Pi has of the same name in the project. What only the last settings had goes
// out of Pi's home, and in the project it is on again.
func TestEntriesSwitchWhatPiHasItself(t *testing.T) {
	env := newPiEnv(t)
	for path, data := range map[string]string{
		filepath.Join(env.work, ".pi", "mcp.json"):                   `{"mcpServers":{"off":{"command":"p"},"on":{"enabled":false}}}`,
		filepath.Join(env.work, ".pi", "settings.json"):              `{"packages":["npm:tools@2",{"source":"npm:other","skills":[]}]}`,
		filepath.Join(env.work, ".pi", "skills", "note", "SKILL.md"): "the project's",
		filepath.Join(env.home, "mcp.json"):                          `{"mcpServers":{"mine":{"command":"m"},"left":{"command":"l"}}}`,
		filepath.Join(env.home, "skills", "note", "SKILL.md"):        "x",
	} {
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, []byte(data), 0o644)
	}
	state := env.script(t)
	server := func(name string, on bool) *corev1.MCPServerConfig {
		return &corev1.MCPServerConfig{Name: name, Kind: string(types.MCPStdio), Command: "c", Enabled: on}
	}
	a, refused := env.openPi(t, &corev1.Config{
		McpServers: []*corev1.MCPServerConfig{server("off", false), server("on", true), server("mine", false)},
		Plugins:    []*corev1.PluginConfig{{Name: "npm:tools"}, {Name: "npm:other", Enabled: true}},
		Skills:     []*corev1.SkillConfig{{Name: "note", Files: map[string][]byte{"SKILL.md": []byte("x")}}},
	}, &corev1.Config{})
	if len(refused) > 0 {
		t.Fatalf("refused %v", refused)
	}
	check := func(want string) {
		t.Helper()
		f, err := a.Facts(ctx(t))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, s := range f.McpServers.Values {
			got = append(got, s.Name+" "+s.State)
		}
		for _, p := range f.Plugins.Values {
			got = append(got, fmt.Sprintf("%s %t", p.Name, p.Enabled))
		}
		if strings.Join(got, ", ") != want {
			t.Errorf("Pi has %s, want %s", strings.Join(got, ", "), want)
		}
	}
	check("left loaded, mine disabled, off disabled, on loaded, other true, tools false")
	if _, err := os.Stat(filepath.Join(env.home, "skills", "note")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a skill that is off is still where Pi finds it: %v", err)
	}
	if _, refused, reopen, err := a.Set(ctx(t), &corev1.Config{}); err != nil || len(refused) > 0 || !reopen {
		t.Fatalf("Set = %v, reopen %t, %v", refused, reopen, err)
	}
	check("left loaded, off loaded, on loaded, other true, tools true")
	if data, err := os.ReadFile(filepath.Join(env.work, ".pi", "settings.json")); err != nil || !strings.Contains(string(data), `"skills": []`) {
		t.Errorf("the project's own filter is gone: %s, %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(env.work, ".pi", "skills", "note", "SKILL.md")); err != nil || string(data) != "the project's" {
		t.Errorf("the project's own skill is gone: %s, %v", data, err)
	}
	if got := calls(t, state); len(got) != 0 {
		t.Errorf("calls of pi for packages that the project has: %v", got)
	}
}

// What Pi's lists have besides the settings is told with the next new ones, and not before every turn.
func TestTheSameSettingsTellNothingOfTheLists(t *testing.T) {
	docs := &corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "docs", Kind: string(types.MCPStdio), Command: "c", Enabled: true}}}
	for what, c := range map[string]struct {
		now              *corev1.Config
		path, file, says string
	}{
		"the agent changed a skill": {&corev1.Config{Skills: []*corev1.SkillConfig{{Name: "note", Files: map[string][]byte{"SKILL.md": []byte("x")}, Enabled: true}}},
			"skills.note", "home/skills/note/SKILL.md", "its own"},
		"the agent changed a server":     {docs, "mcpServers.docs", "home/mcp.json", `{"mcpServers":{"docs":{"command":"its-own"}}}`},
		"the repository has that server": {docs, "mcpServers.docs", "work/.pi/mcp.json", `{"mcpServers":{"docs":{"command":"its-own"}}}`},
		"a plugin named by its source":   {&corev1.Config{Plugins: []*corev1.PluginConfig{{Name: "npm:tools", Enabled: true}}}, "plugins.npm:tools", "home/settings.json", `{"packages":["npm:tools"]}`},
	} {
		t.Run(what, func(t *testing.T) {
			env := newPiEnv(t)
			env.script(t)
			a, refused := env.openPi(t, c.now, &corev1.Config{})
			if len(refused) > 0 {
				t.Fatalf("refused %v", refused)
			}
			dir, name, _ := strings.Cut(c.file, "/")
			file := filepath.Join(map[string]string{"home": env.home, "work": env.work}[dir], name)
			os.MkdirAll(filepath.Dir(file), 0o755)
			if err := os.WriteFile(file, []byte(c.says), 0o644); err != nil {
				t.Fatal(err)
			}
			news := proto.CloneOf(c.now)
			news.Env = map[string]string{"NEW": "1"}
			for _, step := range []struct {
				settings *corev1.Config
				had      []string
			}{{c.now, nil}, {c.now, nil}, {news, []string{"env", c.path}}, {news, nil}} {
				had, refused, _, err := a.Set(ctx(t), step.settings)
				if got := slices.Sorted(maps.Keys(had)); err != nil || len(refused) > 0 || !slices.Equal(got, step.had) {
					t.Errorf("Set says that Pi had something else at %v, refused %v, %v; want %v", got, refused, err, step.had)
				}
			}
		})
	}
}

func TestOneRefusedSettingLeavesTheOthers(t *testing.T) {
	env := newPiEnv(t)
	state := env.script(t)
	a, refused := env.openPi(t, &corev1.Config{SmallModel: ptr("small"), Env: map[string]string{"A=B": "x", "PADDOCK_TEST_PI": "1", "PI_CODING_AGENT_SESSION_DIR": "/x"},
		McpServers: []*corev1.MCPServerConfig{{Name: "bad", Kind: string(types.MCPStdio), Enabled: true}, {Name: "good", Kind: string(types.MCPStdio), Command: "g", Enabled: true}},
		Skills:     []*corev1.SkillConfig{{Name: "empty", Enabled: true}, {Name: "note", Files: map[string][]byte{"SKILL.md": []byte("x")}, Enabled: true}}}, &corev1.Config{})
	if got := slices.Sorted(maps.Keys(refused)); !slices.Equal(got, []string{"env", "mcpServers.bad", "skills.empty", "smallModel"}) {
		t.Errorf("refused %v", refused)
	}
	f, err := a.Facts(ctx(t))
	if err != nil || len(f.McpServers.Values) != 1 || f.McpServers.Values[0].Name != "good" {
		t.Errorf("servers %v, %v", f.McpServers, err)
	}
	if _, err := os.Stat(filepath.Join(env.home, "skills", "note", "SKILL.md")); err != nil {
		t.Error(err)
	}
	if set := state.Info(t, 1).Env; set["PADDOCK_TEST_PI"] != "1" || set["PI_CODING_AGENT_SESSION_DIR"] != "" {
		t.Error("the variables that were not refused are not the ones that Pi gets")
	}
}

func TestAPluginChangesItsVersion(t *testing.T) {
	env := newPiEnv(t)
	os.WriteFile(filepath.Join(env.home, "settings.json"), []byte(`{"packages":["npm:tools@1"]}`), 0o644)
	state := env.script(t)
	version := func(source string) *corev1.Config {
		return &corev1.Config{Plugins: []*corev1.PluginConfig{{Name: "tools", Source: &source, Enabled: true}}}
	}
	if _, refused := env.openPi(t, version("npm:tools@2"), version("npm:tools@1")); len(refused) > 0 {
		t.Fatalf("refused %v", refused)
	}
	if got := calls(t, state); !slices.Equal(got, []string{"install npm:tools@2"}) {
		t.Errorf("calls of pi: %v", got)
	}
}

func TestAPiThatEndsAtOnceGivesItsOwnReason(t *testing.T) {
	env := newPiEnv(t)
	env.script(t, fakeharness.Invocation{ExitAtStart: &fakeharness.Exit{Code: 1, Stderr: "EACCES: mkdir '/no'"}})
	_, _, err := Open(ctx(t), env.launch(), adapter.Options{Report: func(adapter.Event) {}}, &corev1.Config{}, &corev1.Config{})
	if err == nil || !strings.HasSuffix(err.Error(), "Pi ended: exit status 1\nEACCES: mkdir '/no'") {
		t.Errorf("Open = %v", err)
	}
}

// An extension of Pi can change the level and the model. The level is set again in the process that runs, and the
// model needs a new one.
func TestSetPutsBackWhatPiLeft(t *testing.T) {
	env := newPiEnv(t)
	reports := func(model string) string {
		return `{"model":{"id":"` + model + `","provider":"p"},"thinkingLevel":"low"}`
	}
	var tr traffic
	tr.send(`{"id":"g","type":"get_state"}`)
	tr.recv(`{"id":"g","type":"response","command":"get_state","success":true,"data":` + reports("m") + `}`)
	inv := invocation(t, tr)
	inv.Answers = map[string]json.RawMessage{"get_state": json.RawMessage(reports("other"))}
	state := env.script(t, inv)
	now := &corev1.Config{Model: ptr("m"), Effort: ptr("high")}
	a, refused := env.openPi(t, now, now)
	if got := fmt.Sprintf("%s", state.Received(t, 1)); len(refused) > 0 || !strings.Contains(got, `"level":"high"`) {
		t.Errorf("refused %v, sent %s; want the effort set again in the process that runs", refused, got)
	}
	had, refused, reopen, err := a.Set(ctx(t), now)
	if err != nil || len(refused) > 0 || !reopen || !maps.Equal(had, map[string]any{"model": "other", "effort": "low"}) {
		t.Errorf("Set = %v, %v, reopen %t, %v; want what Pi has instead, and a new process for the model", had, refused, reopen, err)
	}
}

func TestSkills(t *testing.T) {
	env := newPiEnv(t)
	other := fakeharness.Invocation{Answers: map[string]json.RawMessage{
		"get_commands": json.RawMessage(`{"commands":[{"name":"skill:other","description":"d","source":"skill","sourceInfo":{"path":"/w/.pi/skills/other/SKILL.md","scope":"project"}},{"name":"x","source":"extension"}]}`)}}
	a, _ := env.open(t, other, other)
	refused := a.Set(func(now *corev1.Config) {
		now.Skills = []*corev1.SkillConfig{
			{Name: "mine", Files: map[string][]byte{"SKILL.md": []byte("---\nname: mine\n---\n"), "ref/a.md": []byte("a")}},
			{Name: "bad", Files: map[string][]byte{"SKILL.md": nil, "../x": nil}, Enabled: true},
		}
	})
	if len(refused) != 1 || refused["skills.bad"] == nil {
		t.Errorf("refused %v, want the skill with a file outside of its directory", refused)
	}
	skills := a.Live().Skills.Values
	if len(skills) != 2 {
		t.Fatalf("skills %+v", skills)
	}
	if s := skills[0]; s.Name != "other" || !s.Enabled || s.GetScope() != string(types.ScopeProject) || s.GetDescription() != "d" {
		t.Errorf("loaded skill %+v", s)
	}
	if s := skills[1]; s.Name != "mine" || s.Enabled {
		t.Errorf("disabled skill %+v", s)
	}
	a.Set(func(now *corev1.Config) { now.Skills = nil })
	if skills := a.Live().Skills.Values; len(skills) != 1 {
		t.Errorf("the disabled skill stayed: %+v", skills)
	}
}

// Opening with a session id runs Pi on that session, with the system
// prompt, and reports no new conversation.
func TestReopen(t *testing.T) {
	env := newPiEnv(t)
	env.writeSession(t, "s1", `{"type":"message","id":"u","message":{"role":"user","content":"hi","timestamp":1}}`)
	a, state := env.openWith(t, adapter.Options{SystemPrompt: "Be brief.", Conversation: ptr("s1")}, &corev1.Config{}, runs(t, "p", "m-1", 1000, nil))
	if id := a.conversation(); id != "s1" {
		t.Errorf("Pi is in conversation %q", id)
	}
	args := state.Info(t, 1).Args
	if i := slices.Index(args, "--session-id"); i < 0 || args[i+1] != "s1" {
		t.Errorf("args %q: want --session-id s1", args)
	}
	if !slices.Contains(args, "--system-prompt") {
		t.Errorf("args %q: no system prompt", args)
	}
	for _, ev := range ofType[threadStarted](closed(t, a)) {
		t.Errorf("reopening the session reported %+v", ev)
	}
}

func TestPackageName(t *testing.T) {
	for in, want := range map[string]string{
		"npm:@ex/tools@1.0.0": "@ex/tools", "npm:tools": "tools", "npm:tools@2": "tools",
		"git:github.com/ex/t@v1": "github.com/ex/t", "https://github.com/ex/t": "https://github.com/ex/t", "./local": "./local",
	} {
		if got := packageName(in); got != want {
			t.Errorf("packageName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestToolServerInMCPConfig(t *testing.T) {
	env := newPiEnv(t)
	env.script(t, fakeharness.Invocation{Answers: map[string]json.RawMessage{
		"get_state":         json.RawMessage(`{"model":{"id":"m-1","provider":"paddock","contextWindow":1000},"isCompacting":false,"autoCompactionEnabled":true}`),
		"get_session_stats": json.RawMessage(`{"contextUsage":{"tokens":250,"contextWindow":2000,"percent":12.5}}`)}})
	os.WriteFile(filepath.Join(env.home, "mcp.json"), []byte(`{"mcpServers":{"docs":{"url":"https://x"},"paddock":{"url":"http://old"}},"autoEnableCodemode":false}`), 0o644)
	l := env.launch()
	l.ToolServer = &adapter.ToolServer{Name: "paddock", URL: "http://127.0.0.1:7781/mcp/ses_1", Token: "tok"}
	if openWith(t, l, adapter.Options{}, &corev1.Config{}).Live().Context.MemoryFiles == nil {
		t.Error("the memory files are unknown when no instruction file exists")
	}
	var doc struct {
		Servers  map[string]map[string]any `json:"mcpServers"`
		Codemode bool                      `json:"autoEnableCodemode"`
	}
	data, _ := os.ReadFile(filepath.Join(env.home, "mcp.json"))
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	p := doc.Servers["paddock"]
	if doc.Servers["docs"] == nil || doc.Codemode || p["url"] != "http://127.0.0.1:7781/mcp/ses_1" || p["exposure"] != "direct" ||
		p["headers"].(map[string]any)["Authorization"] != "Bearer tok" {
		t.Fatalf("mcp.json = %s", data)
	}
}

func TestEffort(t *testing.T) {
	env := newPiEnv(t)
	levels := json.RawMessage(`{"levels":["low","medium","high","xhigh","max"]}`)
	second := runs(t, "anthropic", "other", 0, nil)
	second.Answers = map[string]json.RawMessage{"get_available_thinking_levels": levels,
		"get_state": json.RawMessage(`{"model":{"id":"other","provider":"anthropic"},"thinkingLevel":"off"}`)}
	a, state := env.open(t, fakeharness.Invocation{Answers: map[string]json.RawMessage{"get_available_thinking_levels": levels}}, second)
	a.runs()
	if err := a.SetEffort(types.EffortXHigh); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%s", state.Received(t, 1)); !strings.Contains(got, `"level":"xhigh"`) {
		t.Errorf("sent %s, want set_thinking_level", got)
	}
	if err := a.SetModel("other"); err != nil {
		t.Fatal(err)
	}
	if args := strings.Join(state.Info(t, 2).Args, " "); !strings.Contains(args, "--thinking xhigh") {
		t.Errorf("second process args %v", args)
	}
	if e := a.Live().Effort; e == nil || *e != "" {
		t.Errorf("the effort at thinking level off = %v, want an empty one", e)
	}
}

// That Pi does not say which levels a model has is not that the model has none.
func TestAnEffortThatCannotBeChecked(t *testing.T) {
	a, _ := newPiEnv(t).open(t, fakeharness.Invocation{Answers: map[string]json.RawMessage{"get_available_thinking_levels": json.RawMessage(`{}`)}})
	if err := a.SetEffort(types.EffortHigh); err == nil || errors.Is(err, adapter.ErrEffortUnsupported) {
		t.Errorf("SetEffort = %v, want that the levels are not known", err)
	}
}

func TestEffortClampedByPendingModel(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.steer("s1", "go on")
	tr.steerTaken("go on")
	tr.reply(2000, "ok")
	tr.settled(false)
	first := invocation(t, tr)
	first.Answers = map[string]json.RawMessage{"get_available_thinking_levels": json.RawMessage(`{"levels":["low","medium","high","xhigh"]}`)}
	a, state := env.open(t, first, fakeharness.Invocation{Answers: map[string]json.RawMessage{
		"get_state": json.RawMessage(`{"model":{"id":"other","provider":"anthropic"},"thinkingLevel":"high"}`)}})
	if err := a.SetEffort(types.EffortXHigh); err != nil {
		t.Fatal(err)
	}
	a.give("m1")
	if err := a.SetModel("other"); err != nil {
		t.Fatal(err)
	}
	if err := a.Deliver(userMsg("m2", "go on")); err != nil {
		t.Fatal(err)
	}
	untilTurnEnded(t, a)
	if no := a.runs()["effort"]; !errors.Is(no, adapter.ErrEffortUnsupported) {
		t.Errorf("the effort is refused with %v, want that the new model does not have it", no)
	}
	if m := a.Live().GetModel(); m != "other" {
		t.Fatalf("Pi runs %q", m)
	}
	if args := strings.Join(state.Info(t, 2).Args, " "); !strings.Contains(args, "--thinking xhigh") {
		t.Errorf("second process args %v", args)
	}
	if e := a.Live().GetEffort(); e != "high" {
		t.Errorf("effort after the clamp = %q, want high", e)
	}
	a.Wait("change of the effort", func(ev adapter.Event) bool {
		h, ok := ev.Data.(harnessChanged)
		return ok && h.Sections.GetEffort() == "high"
	})
}

func TestQueryBeforeTurnStartsNoConversation(t *testing.T) {
	env := newPiEnv(t)
	a, state := env.open(t, invocation(t, turn()))
	if id := a.conversation(); id != "" {
		t.Errorf("Pi is in conversation %s before any turn", id)
	}
	a.give("m1")
	evs := untilTurnEnded(t, a)
	args := state.Info(t, 1).Args
	id := args[slices.Index(args, "--session-id")+1]
	var starts []threadStarted
	for _, ev := range evs {
		switch data := ev.Data.(type) {
		case threadStarted:
			starts = append(starts, data)
		case turnStarted:
			if len(starts) == 0 {
				t.Error("TurnStarted before the main ThreadStarted")
			}
		}
	}
	if len(starts) != 1 || starts[0].GetHarnessSessionId() != id {
		t.Errorf("ThreadStarted %+v, want one with session %s", starts, id)
	}
}

func TestCompactOfAnEmptySessionStartsNoConversation(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.send(`{"id":"k1","type":"compact"}`)
	tr.recv(`{"type":"compaction_start","reason":"manual"}`,
		`{"type":"compaction_end","reason":"manual","aborted":false,"willRetry":false,"errorMessage":"Compaction failed: Nothing to compact (session too small)"}`,
		`{"id":"k1","type":"response","command":"compact","success":false,"error":"Nothing to compact (session too small)"}`)
	tr.prompt()
	tr.runStart()
	tr.reply(2000, "ok")
	tr.settled(false)
	a, state := env.open(t, invocation(t, tr))
	if err := a.Compact(compactMessage("c1")); err != nil {
		t.Fatal(err)
	}
	if evs := untilTurnEnded(t, a); len(ofType[threadStarted](evs)) != 0 {
		t.Errorf("the compaction of an empty session reported a conversation: %+v", evs)
	}
	if id := a.conversation(); id != "" {
		t.Errorf("Pi is in conversation %s after the compaction", id)
	}
	a.give("m1")
	evs := untilTurnEnded(t, a)
	args := state.Info(t, 1).Args
	id := args[slices.Index(args, "--session-id")+1]
	if starts := ofType[threadStarted](evs); len(starts) != 1 || starts[0].GetHarnessSessionId() != id {
		t.Errorf("ThreadStarted %+v, want one with session %s", starts, id)
	}
}

// TestFailedRunCause: a run Pi ends with an error, or aborts without a
// stop, fails the turn with Pi's errorMessage, raised first, or with the
// adapter's account when Pi gives none.
func TestFailedRunCause(t *testing.T) {
	for _, tt := range []struct {
		name, stop, message string
		aborted             bool
		want                string
	}{
		{"error without a message", "error", "", false, "Pi ended the run with an error and gave no message."},
		{"aborted with a message", "aborted", "Request was aborted by an extension", true, "Request was aborted by an extension"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := newPiEnv(t)
			var tr traffic
			tr.prompt()
			tr.runStart()
			tr.recv(`{"type":"message_start","message":{"role":"assistant","content":[],"timestamp":3}}`,
				fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":%q,"errorMessage":%q,"timestamp":3}}`, tt.stop, tt.message))
			tr.settled(tt.aborted)
			a, _ := env.open(t, invocation(t, tr))
			a.give("m1")
			evs := untilTurnEnded(t, a)
			want := types.TurnError{Type: types.ErrorHarnessFailed, Message: tt.want}
			if failed := adaptertest.Failures(evs); len(failed) != 1 || failed[0] != want || ofType[turnEnded](evs)[0].Summary == nil {
				t.Errorf("TurnFailed %+v, want %+v with a summary", failed, want)
			}
			raised := ofType[errorRaised](evs)
			if tt.message == "" && len(raised) != 0 || tt.message != "" && (len(raised) != 1 || raised[0].Message != tt.message) {
				t.Errorf("ErrorRaised %+v, want Pi's message alone, raised only when Pi gave one", raised)
			}
		})
	}
}

func TestAnEffortIsCheckedEvenIfPiHasIt(t *testing.T) {
	a, _ := newPiEnv(t).openWith(t, adapter.Options{}, &corev1.Config{Model: ptr("m"), Effort: ptr("xhigh")}, fakeharness.Invocation{Answers: map[string]json.RawMessage{
		"get_state":                     json.RawMessage(`{"model":{"id":"m","provider":"test"},"thinkingLevel":"xhigh"}`),
		"get_available_thinking_levels": json.RawMessage(`{"levels":["high"]}`)}})
	if refused := a.runs(); len(refused) != 1 || !errors.Is(refused["effort"], adapter.ErrEffortUnsupported) {
		t.Fatalf("refused %v", refused)
	}
	if e := a.Live().GetEffort(); e != "xhigh" {
		t.Errorf("effort = %q", e)
	}
}
