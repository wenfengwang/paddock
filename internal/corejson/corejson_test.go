// SPDX-License-Identifier: AGPL-3.0-only

package corejson

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	structName = "google.protobuf.Struct"
	eventName  = corePackage + ".Event"
)

func coreMessages(t *testing.T) []protoreflect.MessageType {
	t.Helper()
	var out []protoreflect.MessageType
	protoregistry.GlobalTypes.RangeMessages(func(mt protoreflect.MessageType) bool {
		md := mt.Descriptor()
		if md.ParentFile().Package() == corePackage && md.FullName() != eventDataName {
			out = append(out, mt)
		}
		return true
	})
	if len(out) < 60 {
		t.Fatalf("found only %d core message types", len(out))
	}
	return out
}

// fill sets every field of m to a distinct non-zero value, choosing the
// content case that matches the message kind and the data case that matches
// the event type.
func fill(m protoreflect.Message, depth int) {
	md := m.Descriptor()
	switch md.FullName() {
	case valueName:
		v, _ := structpb.NewValue(map[string]any{"b": []any{1.5, "x", true, nil}, "a": map[string]any{"z": 1.0, "y": "<&>"}})
		proto.Merge(m.Interface(), v)
		return
	case structName:
		s, _ := structpb.NewStruct(map[string]any{"title": "t", "n": 2.0})
		proto.Merge(m.Interface(), s)
		return
	case messageName:
		msg := m.Interface().(*corev1.Message)
		msg.Kind = "assistant.tool_result"
		msg.Content = &corev1.Message_ToolResult{ToolResult: &corev1.ToolResultContent{}}
		fill(msg.GetToolResult().ProtoReflect(), depth+1)
	case eventDataName:
		return
	}
	if untagged(md) {
		fd := md.Oneofs().Get(0).Fields().Get(0)
		v := m.NewField(fd)
		fill(v.Message(), depth+1)
		m.Set(fd, v)
		return
	}
	fields := md.Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if od := fd.ContainingOneof(); od != nil && !od.IsSynthetic() {
			continue
		}
		if md.FullName() == messageName && fd.Name() == "kind" {
			continue
		}
		switch {
		case fd.IsList():
			l := m.Mutable(fd).List()
			for j := 0; j < 2; j++ {
				l.Append(sample(fd, l.NewElement, depth, j))
			}
		case fd.IsMap():
			mp := m.Mutable(fd).Map()
			for j, k := range []string{"zeta", "alpha"} {
				mp.Set(protoreflect.ValueOfString(k).MapKey(), sample(fd.MapValue(), mp.NewValue, depth, j))
			}
		default:
			m.Set(fd, sample(fd, func() protoreflect.Value { return m.NewField(fd) }, depth, i))
		}
	}
}

func stopMessage() *corev1.Message {
	return &corev1.Message{Kind: "user.stop", Content: &corev1.Message_Stop{Stop: &corev1.StopContent{}}}
}

// minimal leaves every field unset except the messages a valid value needs.
func minimal(m protoreflect.Message) protoreflect.Message {
	if m.Descriptor().FullName() == messageName {
		proto.Merge(m.Interface(), stopMessage())
		return m
	}
	if untagged(m.Descriptor()) {
		fd := m.Descriptor().Oneofs().Get(0).Fields().Get(0)
		v := m.NewField(fd)
		minimal(v.Message())
		m.Set(fd, v)
		return m
	}
	fields := m.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		switch {
		case fd.IsList() || fd.IsMap() || fd.HasOptionalKeyword():
		case isTime(fd):
			m.Set(fd, protoreflect.ValueOfString(FormatTime(time.UnixMilli(0))))
		case fd.Kind() == protoreflect.MessageKind && fd.Message().FullName() == messageName:
			m.Set(fd, protoreflect.ValueOfMessage(stopMessage().ProtoReflect()))
		case fd.Kind() == protoreflect.MessageKind && fd.Message().ParentFile().Package() == corePackage &&
			fd.ContainingOneof() == nil:
			minimal(m.Mutable(fd).Message())
		}
	}
	return m
}

func sample(fd protoreflect.FieldDescriptor, newMessage func() protoreflect.Value, depth, n int) protoreflect.Value {
	switch fd.Kind() {
	case protoreflect.StringKind:
		if isTime(fd) {
			return protoreflect.ValueOfString(FormatTime(time.UnixMilli(1_796_000_000_000 + int64(n))))
		}
		return protoreflect.ValueOfString(fmt.Sprintf("%s-%d \"é\"", fd.Name(), n))
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(true)
	case protoreflect.Int32Kind:
		return protoreflect.ValueOfInt32(int32(2147483600 + n))
	case protoreflect.Int64Kind:
		return protoreflect.ValueOfInt64(int64(9007199254740993 + n))
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(0.0125 + float64(n))
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes([]byte{0, 0xff, byte(n)})
	case protoreflect.MessageKind:
		v := newMessage()
		fill(v.Message(), depth+1)
		return v
	}
	panic(fmt.Sprintf("no sample for %s", fd.FullName()))
}

func roundTrip(t *testing.T, msg proto.Message, wantEqual bool) []byte {
	t.Helper()
	b, err := Marshal(msg)
	if err != nil {
		t.Fatalf("%T: marshal: %v", msg, err)
	}
	back := msg.ProtoReflect().New().Interface()
	if err := Unmarshal(b, back); err != nil {
		t.Fatalf("%T: unmarshal %s: %v", msg, b, err)
	}
	if wantEqual && !proto.Equal(back, msg) {
		t.Fatalf("%T: round trip changed the value:\n got %v\nwant %v", msg, back, msg)
	}
	again, err := Marshal(back)
	if err != nil {
		t.Fatalf("%T: marshal again: %v", msg, err)
	}
	if !bytes.Equal(again, b) {
		t.Fatalf("%T: round trip changed the JSON:\n got %s\nwant %s", msg, again, b)
	}
	return b
}

func eventWith(caseFD protoreflect.FieldDescriptor, data protoreflect.Message) *corev1.Event {
	ed := &corev1.EventData{}
	ed.ProtoReflect().Set(caseFD, protoreflect.ValueOfMessage(data))
	return &corev1.Event{Type: EventType(ed), Data: ed}
}

func TestRoundTripEveryType(t *testing.T) {
	for _, mt := range coreMessages(t) {
		if mt.Descriptor().FullName() == eventName {
			continue
		}
		full := mt.New()
		fill(full, 0)
		roundTrip(t, full.Interface(), true)
		roundTrip(t, minimal(mt.New()).Interface(), false)
	}
}

func TestRoundTripEveryEventType(t *testing.T) {
	cases := unionOf((&corev1.EventData{}).ProtoReflect().Descriptor()).Fields()
	if cases.Len() != 53 {
		t.Fatalf("EventData has %d cases, want 51 stored and 2 live-only", cases.Len())
	}
	for i := 0; i < cases.Len(); i++ {
		fd := cases.Get(i)
		dm, err := protoregistry.GlobalTypes.FindMessageByName(fd.Message().FullName())
		if err != nil {
			t.Fatal(err)
		}
		filled := dm.New()
		fill(filled, 0)
		ev := eventWith(fd, filled)
		full := &corev1.Event{}
		fill(full.ProtoReflect(), 0)
		full.Type, full.Data = ev.Type, ev.Data
		b := roundTrip(t, full, true)

		raw, err := Marshal(filled.Interface())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(b, append([]byte(`"data":`), raw...)) {
			t.Errorf("%s: data not written as the case alone: %s", fd.Name(), b)
		}
		got, err := UnmarshalEventData(ev.Type, raw)
		if err != nil {
			t.Fatalf("%s: %v", fd.Name(), err)
		}
		if !proto.Equal(got, ev.Data) {
			t.Errorf("%s: UnmarshalEventData = %v, want %v", fd.Name(), got, ev.Data)
		}
		if got := EventData(filled.Interface()); !proto.Equal(got, ev.Data) || EventType(got) != ev.Type {
			t.Errorf("%s: EventData = %s %v, want %v", fd.Name(), EventType(got), got, ev.Data)
		}

		roundTrip(t, minimal(eventWith(fd, minimal(dm.New())).ProtoReflect()).Interface(), false)
	}
}

func TestModelMessageStoppedEventType(t *testing.T) {
	const typ = "session.model_message.stopped"
	raw := []byte(`{"modelMessageId":"m1","stopReason":"tool_use"}`)
	data, err := UnmarshalEventData(typ, raw)
	if err != nil {
		t.Fatal(err)
	}
	stop := data.GetSessionModelMessageStopped()
	if stop.GetModelMessageId() != "m1" || stop.GetStopReason() != "tool_use" {
		t.Fatalf("decoded %v", data)
	}
	ev := &corev1.Event{Type: typ, Data: data, OccurredAt: "2026-12-03T10:00:00.000Z", RecordedAt: "2026-12-03T10:00:00.001Z"}
	roundTrip(t, ev, false)
	for _, wrong := range []string{"session.model.message_stopped", "session.model.message.stopped", "session_model_message_stopped"} {
		if _, err := UnmarshalEventData(wrong, raw); err == nil {
			t.Errorf("decoded %q as %s", wrong, typ)
		}
		ev.Type = wrong
		if _, err := Marshal(ev); err == nil {
			t.Errorf("encoded %s as %q", typ, wrong)
		}
	}
}

func marshalString(t *testing.T, m proto.Message) string {
	t.Helper()
	b, err := Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestJSONShape(t *testing.T) {
	tests := []struct {
		name string
		msg  proto.Message
		want string
	}{
		{
			"unset nullable fields are null",
			&corev1.SessionThreadStartedData{Kind: "subagent"},
			`{"kind":"subagent","harnessSessionId":null,"parentThreadId":null,"spawnedBy":null,"agentType":null,"description":null,"prompt":null,"background":null}`,
		},
		{
			"set optional zero values are written",
			&corev1.SessionTaskEndedData{TaskId: "t", Outcome: "failed", ExitCode: proto.Int64(0)},
			`{"taskId":"t","outcome":"failed","exitCode":0,"output":null}`,
		},
		{
			"a partial can have a block index of zero without a model message id",
			&corev1.MessagePartialData{MessageId: "msg_a", Kind: "assistant.reason", Text: "think", BlockIndex: proto.Int64(0)},
			`{"messageId":"msg_a","kind":"assistant.reason","text":"think","modelMessageId":null,"blockIndex":0}`,
		},
		{
			"a partial can have a model message id without a block index",
			&corev1.MessagePartialData{MessageId: "msg_b", Kind: "assistant.text", Text: "text", ModelMessageId: proto.String("m1")},
			`{"messageId":"msg_b","kind":"assistant.text","text":"text","modelMessageId":"m1","blockIndex":null}`,
		},
		{
			"what a harness had is null where it had nothing",
			&corev1.SessionConfigAppliedData{Commit: "c", Had: map[string]*structpb.Value{"model": structpb.NewStringValue("a"), "mcpServers.github": structpb.NewNullValue()}},
			`{"commit":"c","config":{"model":null,"smallModel":null,"effort":null,"speed":null,"permissionMode":null,"rules":null,"env":{},"mcpServers":[],"plugins":[],"marketplaces":[],"skills":[],"askUserTimeout":null},"had":{"mcpServers.github":null,"model":"a"},"refused":{}}`,
		},
		{
			"a marker leaves out what no end user may see",
			&corev1.AgentCommitRolledBackData{Commit: "c", From: "b", Error: &corev1.HarnessError{Type: "harness_failed", Message: "exit 1"}},
			`{"commit":"c","from":"b","error":{"type":"harness_failed","message":"exit 1","httpStatus":null}}`,
		},
		{
			"harness sections leave out unchanged sections",
			&corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{
				Skills: &corev1.LiveSkillList{},
			}},
			`{"sections":{"skills":[]}}`,
		},
		{
			"an empty harness sections object",
			&corev1.SessionHarnessChangedData{},
			`{"sections":{}}`,
		},
		{
			"a live-only event has no id or seq",
			&corev1.Event{
				Type: "message.progress", AgentId: "a", SessionId: proto.String("s"),
				ThreadId: proto.String("main"), TurnId: proto.String("trn"),
				Actor:      &corev1.Actor{Kind: "agent"},
				OccurredAt: "2026-12-03T10:00:00.000Z", RecordedAt: "2026-12-03T10:00:00.001Z",
				Data: &corev1.EventData{Data: &corev1.EventData_MessageProgress{
					MessageProgress: &corev1.MessageProgressData{CallId: "c", Text: "out"},
				}},
			},
			`{"type":"message.progress","agentId":"a","sessionId":"s","threadId":"main","turnId":"trn","actor":{"kind":"agent","id":null,"name":null},"cause":null,"occurredAt":"2026-12-03T10:00:00.000Z","recordedAt":"2026-12-03T10:00:00.001Z","data":{"callId":"c","text":"out"}}`,
		},
		{
			"nullable lists: unset is null, empty is []",
			&corev1.LiveFacts{Commands: &corev1.CommandList{}},
			`{"model":null,"smallModel":null,"effort":null,"speed":null,"permissionMode":null,"rules":null,"mcpServers":null,"marketplaces":null,"plugins":null,"skills":null,"env":null,"context":null,"commands":[],"subagents":null}`,
		},
		{
			"live facts with commands, and env values that may be null",
			&corev1.LiveFacts{Env: &corev1.NullableStringMap{Values: map[string]*corev1.NullableString{
				"PATH": {Value: proto.String("/usr/bin")}, "API_KEY": {},
			}}, Commands: &corev1.CommandList{
				Values: []*corev1.Command{{Name: "review", ArgumentHint: proto.String("[pr]")}},
			}},
			`{"model":null,"smallModel":null,"effort":null,"speed":null,"permissionMode":null,"rules":null,"mcpServers":null,"marketplaces":null,"plugins":null,"skills":null,"env":{"API_KEY":null,"PATH":"/usr/bin"},"context":null,"commands":[{"name":"review","description":null,"argumentHint":"[pr]","scope":null}],"subagents":null}`,
		},
		{
			"a question answered by the timeout",
			&corev1.SessionQuestionAnsweredData{QuestionId: "evt_q", By: "timeout", Answers: map[string]*corev1.QuestionAnswer{"1": {}, "2": {Text: proto.String("x")}}},
			`{"questionId":"evt_q","by":"timeout","answers":{"1":{"optionIds":[]},"2":{"optionIds":[],"text":"x"}}}`,
		},
		{
			"agent created bare",
			&corev1.AgentLifecycleCreatedData{Metadata: &structpb.Struct{}},
			`{"templateVersion":null,"metadata":{}}`,
		},
		{
			"session created with its harness and config layer",
			&corev1.SessionLifecycleCreatedData{Harness: "pi", Config: &corev1.LayerConfig{PermissionMode: proto.String("bypass")}, Metadata: &structpb.Struct{}},
			`{"harness":"pi","config":{"model":null,"smallModel":null,"effort":null,"speed":null,"permissionMode":"bypass","rules":null,"env":{},"mcpServers":[],"plugins":[],"marketplaces":[],"skills":[],"askUserTimeout":null},"metadata":{},"externalId":null,"cwd":null}`,
		},
		{
			"agent metadata changes",
			&corev1.AgentMetadataUpdatedData{Changes: map[string]*corev1.FieldChange{"team": {From: structpb.NewNullValue(), To: structpb.NewStringValue("infra")}}},
			`{"changes":{"team":{"from":null,"to":"infra"}}}`,
		},
		{
			"required messages are written when unset",
			&corev1.TurnStats{},
			`{"usage":{"inputTokens":0,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0},"costUsd":null,"stopReason":null,"roundTrips":null,"durationMs":null,"context":null}`,
		},
		{
			"context writes the embedded usage fields first",
			&corev1.LiveContext{UsedTokens: proto.Int64(5), WindowTokens: 10, Breakdown: &corev1.ContextCategoryList{
				Values: []*corev1.ContextCategory{{Name: "Messages", Tokens: 5}},
			}},
			`{"usedTokens":5,"windowTokens":10,"autoCompact":{"thresholdTokens":null,"enabled":null,"running":null},"breakdown":[{"name":"Messages","tokens":5}],"memoryFiles":null}`,
		},
		{
			"maps are written with sorted keys, bytes as base64",
			&corev1.SkillConfig{Name: "review", Files: map[string][]byte{"z.md": []byte("z"), "SKILL.md": []byte("# r")}, Enabled: true},
			`{"name":"review","files":{"SKILL.md":"IyBy","z.md":"eg=="},"enabled":true}`,
		},
		{
			"large integers are JSON numbers",
			&corev1.Usage{InputTokens: 9007199254740993},
			`{"inputTokens":9007199254740993,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0}`,
		},
		{
			"cost is a JSON number",
			&corev1.TurnStats{Usage: &corev1.Usage{}, CostUsd: proto.Float64(0.0125)},
			`{"usage":{"inputTokens":0,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0},"costUsd":0.0125,"stopReason":null,"roundTrips":null,"durationMs":null,"context":null}`,
		},
		{
			"HTML characters are not escaped",
			&corev1.TextContent{Text: "a < b && c > d"},
			`{"text":"a < b && c > d"}`,
		},
		{
			"stop content without a target",
			&corev1.Message{Id: "m", Kind: "user.stop", Content: &corev1.Message_Stop{Stop: &corev1.StopContent{}}, Metadata: &structpb.Struct{}},
			`{"id":"m","kind":"user.stop","threadId":null,"taskId":null,"cancelQueued":false,"replyTo":null,"metadata":{}}`,
		},
		{
			"stop content with a task",
			&corev1.Message{Id: "m", Kind: "user.stop", Content: &corev1.Message_Stop{Stop: &corev1.StopContent{TaskId: proto.String("bg1")}}, Metadata: &structpb.Struct{}},
			`{"id":"m","kind":"user.stop","threadId":null,"taskId":"bg1","cancelQueued":false,"replyTo":null,"metadata":{}}`,
		},
		{
			"system content",
			&corev1.Message{Id: "m", Kind: "system", Content: &corev1.Message_System{System: &corev1.SystemContent{Text: "t", Reason: "recreated"}}},
			`{"id":"m","kind":"system","text":"t","reason":"recreated","replyTo":null,"metadata":{}}`,
		},
		{
			"plan content",
			&corev1.Message{Id: "m", Kind: "assistant.plan", Content: &corev1.Message_Plan{Plan: &corev1.PlanContent{
				Items: []*corev1.PlanItem{{Text: "write the test", Status: "completed"}, {Text: "fix it", Status: "in_progress"}},
			}}},
			`{"id":"m","kind":"assistant.plan","items":[{"text":"write the test","status":"completed"},{"text":"fix it","status":"in_progress"}],"replyTo":null,"metadata":{}}`,
		},
		{
			"tool result content",
			&corev1.Message{Id: "m", Kind: "assistant.tool_result", ReplyTo: &corev1.MessageRef{TurnId: "trn_1", MessageId: "call"}, Content: &corev1.Message_ToolResult{
				ToolResult: &corev1.ToolResultContent{Tool: "shell", Output: structpb.NewStringValue("ok"), IsError: true},
			}},
			`{"id":"m","kind":"assistant.tool_result","tool":"shell","output":"ok","isError":true,"replyTo":{"turnId":"trn_1","messageId":"call"},"metadata":{}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := marshalString(t, tt.msg); got != tt.want {
				t.Errorf("\n got %s\nwant %s", got, tt.want)
			}
			back := tt.msg.ProtoReflect().New().Interface()
			if err := Unmarshal([]byte(tt.want), back); err != nil {
				t.Fatal(err)
			}
			if got := marshalString(t, back); got != tt.want {
				t.Errorf("after decoding:\n got %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestConfigEntryMatchesItsValueInTheLog(t *testing.T) {
	entry := &corev1.MCPServerConfig{
		Name:    "github",
		Kind:    "http",
		Url:     "https://mcp.example.com/github",
		Enabled: true,
	}
	want := `{"name":"github","kind":"http","command":"","args":null,"env":null,"url":"https://mcp.example.com/github","headers":null,"enabled":true}`
	if got := marshalString(t, entry); got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
}

func TestErrors(t *testing.T) {
	marshal := []struct {
		name string
		msg  proto.Message
	}{
		{"content does not match the kind", &corev1.Message{Kind: "user.text", Content: &corev1.Message_Stop{Stop: &corev1.StopContent{}}}},
		{"no content", &corev1.Message{Kind: "user.text"}},
		{"unknown kind", &corev1.Message{Kind: "user.image", Content: &corev1.Message_Text{Text: &corev1.TextContent{}}}},
		{"data does not match the type", &corev1.Event{Type: "message.accepted", Data: &corev1.EventData{
			Data: &corev1.EventData_MessageCancelled{MessageCancelled: &corev1.MessageCancelledData{}},
		}}},
		{"event without data", &corev1.Event{Type: "message.accepted"}},
		{"event data without a case", &corev1.EventData{}},
	}
	for _, tt := range marshal {
		if _, err := Marshal(tt.msg); err == nil {
			t.Errorf("Marshal: %s: no error", tt.name)
		}
	}

	unmarshal := []struct {
		name string
		json string
		msg  proto.Message
	}{
		{"unknown field", `{"messageId":"m","extra":1}`, &corev1.MessageAcceptedData{}},
		{"unknown kind", `{"id":"m","kind":"user.image"}`, &corev1.Message{}},
		{"unknown event type", `{"type":"agent.thing.happened","data":{}}`, &corev1.Event{}},
		{"wrong JSON type", `{"messageId":1}`, &corev1.MessageAcceptedData{}},
		{"not an object", `[]`, &corev1.MessageAcceptedData{}},
		{"null", `null`, &corev1.MessageAcceptedData{}},
		{"bad base64", `{"name":"s","files":{"a":"!"}}`, &corev1.SkillConfig{}},
	}
	for _, tt := range unmarshal {
		if err := Unmarshal([]byte(tt.json), tt.msg); err == nil {
			t.Errorf("Unmarshal: %s: no error", tt.name)
		}
		if err := UnmarshalStored([]byte(tt.json), tt.msg); (err == nil) != (tt.name == "unknown field") {
			t.Errorf("UnmarshalStored: %s: %v", tt.name, err)
		}
	}
	if _, err := UnmarshalEventData("agent.thing.happened", []byte(`{}`)); err == nil {
		t.Error("UnmarshalEventData: unknown type: no error")
	}
}

func TestTime(t *testing.T) {
	at := time.Date(2026, 12, 3, 18, 0, 0, 120_456_789, time.FixedZone("x", -8*3600))
	s := FormatTime(at)
	if s != "2026-12-04T02:00:00.120Z" {
		t.Fatalf("FormatTime = %q", s)
	}
	back, err := ParseTime(s)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Equal(at.Truncate(time.Millisecond)) {
		t.Fatalf("ParseTime = %v", back)
	}
	for _, bad := range []string{"2026-12-04T02:00:00Z", "2026-12-04T02:00:00.12Z", "2026-12-04T02:00:00.120+01:00"} {
		if _, err := ParseTime(bad); err == nil {
			t.Errorf("ParseTime(%q): no error", bad)
		}
	}
}

// filledEvent gives an event with every field set and data of the first case.
func filledEvent(t *testing.T) *corev1.Event {
	t.Helper()
	fd := unionOf((&corev1.EventData{}).ProtoReflect().Descriptor()).Fields().Get(0)
	dm, err := protoregistry.GlobalTypes.FindMessageByName(fd.Message().FullName())
	if err != nil {
		t.Fatal(err)
	}
	data := dm.New()
	fill(data, 0)
	ev := eventWith(fd, data)
	full := &corev1.Event{}
	fill(full.ProtoReflect(), 0)
	full.Type, full.Data = ev.Type, ev.Data
	return full
}

func TestTimesMustBeInTheLogsForm(t *testing.T) {
	for _, at := range []string{"2026-12-03T10:00:00Z", "2026-12-03T10:00:00.120+01:00", "", "2026-12-03T10:00:00.1200Z"} {
		ev := filledEvent(t)
		ev.OccurredAt = at
		if _, err := Marshal(ev); err == nil || !strings.Contains(err.Error(), "occurred_at") {
			t.Errorf("Marshal with occurredAt %q: err = %v, want an occurred_at error", at, err)
		}
	}
	ev := filledEvent(t)
	b, err := Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	good := `"occurredAt":"` + ev.GetOccurredAt() + `"`
	bad := bytes.Replace(b, []byte(good), []byte(`"occurredAt":"2026-12-03T10:00:00Z"`), 1)
	if bytes.Equal(bad, b) {
		t.Fatal("occurredAt not found in encoding")
	}
	if err := Unmarshal(bad, &corev1.Event{}); err == nil || !strings.Contains(err.Error(), "occurredAt") {
		t.Errorf("Unmarshal with a time without milliseconds: err = %v", err)
	}
}

func TestUnmarshalRejectsWhatMarshalRefuses(t *testing.T) {
	for _, c := range []struct{ name, in string }{
		{"null id", `{"id":null,"kind":"user.text","replyTo":null,"metadata":{},"text":"hi"}`},
		{"null metadata", `{"id":"m1","kind":"user.text","replyTo":null,"metadata":null,"text":"hi"}`},
		{"no kind", `{"id":"m1","replyTo":null,"metadata":{},"text":"hi"}`},
	} {
		if err := Unmarshal([]byte(c.in), &corev1.Message{}); err == nil {
			t.Errorf("%s: Unmarshal succeeded", c.name)
		}
	}
	ev := filledEvent(t)
	b, err := Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(map[string]json.RawMessage){
		func(o map[string]json.RawMessage) { delete(o, "data") },
		func(o map[string]json.RawMessage) { o["actor"] = json.RawMessage("null") },
		func(o map[string]json.RawMessage) { o["type"] = json.RawMessage("null") },
	} {
		o := maps.Clone(obj)
		mutate(o)
		in, _ := json.Marshal(o)
		if err := Unmarshal(in, &corev1.Event{}); err == nil {
			t.Errorf("Unmarshal(%s) succeeded", in)
		}
	}
}

func TestJSONB(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":"b"}`:                         `{"a":"b"}`,
		`{"a":"\u0000"}`:                    `{"a":"�"}`,
		`{"a":"\\u0000"}`:                   `{"a":"\\u0000"}`,
		`["x\u0000y",1.50,{"\u0000":null}]`: `["x�y",1.50,{"�":null}]`,
		`"\\\u0000"`:                        `"\\�"`,
	} {
		if got := string(JSONB([]byte(in))); got != want {
			t.Errorf("JSONB(%s) = %s; want %s", in, got, want)
		}
	}
}
