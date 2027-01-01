// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"testing"
)

var jsonBlock = regexp.MustCompile("(?s)```json\n(.*?)```")

func coreModelExamples(t *testing.T) [][]byte {
	t.Helper()
	doc, err := os.ReadFile("../../../design/spec/261-core-model.md")
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for _, m := range jsonBlock.FindAllSubmatch(doc, -1) {
		out = append(out, m[1])
	}
	return out
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

func TestGoldenCoreModelExamples(t *testing.T) {
	examples := coreModelExamples(t)
	types := []func() any{
		func() any { return new(Message) },
		func() any { return new(Event) },
		func() any { return new(SessionConfigAppliedData) },
		func() any { return new(SessionTurnEndedData) },
		func() any { return new(SessionRunEndedData) },
		func() any { return new(MessageQueuedData) },
		func() any { return new(MessageCreatedData) },
	}
	if len(examples) != len(types) {
		t.Fatalf("261 has %d JSON examples, the golden test covers %d", len(examples), len(types))
	}
	for i, example := range examples {
		want := new(bytes.Buffer)
		if err := json.Compact(want, example); err != nil {
			t.Fatalf("example %d: %v", i, err)
		}
		v := types[i]()
		if err := json.Unmarshal(example, v); err != nil {
			t.Fatalf("example %d (%T): %v", i, v, err)
		}
		if got := encode(t, v); !bytes.Equal(got, want.Bytes()) {
			t.Errorf("example %d (%T):\n got %s\nwant %s", i, v, got, want.Bytes())
		}
	}
}

func TestEventDecode(t *testing.T) {
	examples := coreModelExamples(t)
	var ev Event
	if err := json.Unmarshal(examples[1], &ev); err != nil {
		t.Fatal(err)
	}
	data, err := ev.Decode()
	if err != nil {
		t.Fatal(err)
	}
	settings, ok := data.(*SessionConfigUpdatedData)
	if !ok {
		t.Fatalf("Decode() = %T, want *SessionConfigUpdatedData", data)
	}
	if settings.From.Model != nil || settings.To.Model == nil || *settings.To.Model != "claude-opus-5-5" {
		t.Errorf("Decode() = %+v", settings)
	}

	ev.Type = "agent.future.thing"
	data, err = ev.Decode()
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := data.(UnknownData); !ok || u.Type != "agent.future.thing" || !bytes.Equal(u.Data, ev.Data) {
		t.Errorf("Decode() of an unknown type = %#v", data)
	}
}

func TestModelMessageStoppedDecode(t *testing.T) {
	var ev Event
	if err := json.Unmarshal(fixture(t, "Event/session-model-message-stopped.json"), &ev); err != nil {
		t.Fatal(err)
	}
	data, err := ev.Decode()
	if err != nil {
		t.Fatal(err)
	}
	stop, ok := data.(*SessionModelMessageStoppedData)
	if ev.Type != EventTypeSessionModelMessageStopped || !ok || stop.ModelMessageID != "m1" || stop.StopReason != "tool_use" {
		t.Fatalf("%s decoded as %#v", ev.Type, data)
	}
}

func TestAKnownTypeWithInvalidDataIsAnError(t *testing.T) {
	ev := Event{Type: EventTypeSessionTurnEnded, Data: json.RawMessage(`{"outcome":5}`)}
	if data, err := ev.Decode(); err == nil {
		t.Errorf("Decode() = %#v, want an error", data)
	}
	var msg Message
	if err := json.Unmarshal([]byte(`{"id":"msg_1","kind":"assistant.tool_call","tool":5}`), &msg); err == nil {
		t.Errorf("Unmarshal() = %#v, want an error", msg)
	}
}

func TestEmptyCollectionsAreWrittenEmpty(t *testing.T) {
	for _, turn := range []any{Turn{}, TurnHead{}} {
		if got := encode(t, turn); !bytes.Contains(got, []byte(`"modelMessageStops":{}`)) {
			t.Errorf("%T: %s", turn, got)
		}
	}
	got := encode(t, MessageCreatedData{Message: Message{ID: "msg_1", Kind: MessageKindAssistantPlan}, State: "complete"})
	want := `{"message":{"id":"msg_1","kind":"assistant.plan","items":[],"replyTo":null,"metadata":{}},"state":"complete","modelMessageId":null,"blockIndex":null}`
	if string(got) != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
}
