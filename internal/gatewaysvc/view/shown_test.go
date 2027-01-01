// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"cmp"
	"slices"
	"strings"
	"testing"

	optionspb "go.paddockai.dev/agentsdk/proto/paddock"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wenfengwang/paddock/internal/corejson"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// public are the fields of an item's and a marker's message and data that whoever reads the view sees. Those with a minus only
// the log shows. What the config events show of a config is tested in apitest.
var public = map[string]string{
	"Message":                     "id kind text assistant_text stop compact tool_call tool_result system plan reply_to metadata",
	"MessageRef":                  "turn_id message_id",
	"TextContent":                 "text attachments",
	"Attachment":                  "name path media_type size sha256",
	"AssistantTextContent":        "text phase",
	"StopContent":                 "thread_id task_id cancel_queued",
	"CompactContent":              "",
	"ToolCallContent":             "tool raw_name input",
	"ToolResultContent":           "tool output is_error report",
	"SystemContent":               "text reason",
	"PlanContent":                 "items",
	"PlanItem":                    "text status",
	"SessionThreadStartedData":    "kind harness_session_id parent_thread_id spawned_by agent_type description prompt background",
	"SessionTaskStartedData":      "task_id kind command description",
	"SessionContextCompactedData": "trigger tokens_before tokens_after",
	"SessionErrorRaisedData":      "type message retrying attempt http_status",
	"SessionHarnessEmittedData":   "raw_type raw",
	"SessionQuestionAskedData":    "questions",
	"Question":                    "id header prompt options multi_select free_text",
	"QuestionOption":              "id label description",
	"AgentSandboxSleptData":       "",
	"AgentSandboxWokeData":        "trigger",
	"AgentSandboxLostData":        "message",
	"AgentSandboxRecreatedData":   "",
	"AgentSandboxFailedData":      "reason message",
	"AgentSandboxRolledBackData":  "snapshot_at",
	"AgentSandboxRebootedData":    "reason",
	"AgentDaemonUpgradedData":     "from to",
	"AgentCommitAcceptedData":     "commit -previous message author files",
	"CommitAuthor":                "kind session_id",
	"AgentCommitRolledBackData":   "commit from -to -session_id error",
	"HarnessError":                "type message http_status",
	"AgentMetadataUpdatedData":    "changes",
	"SessionMetadataUpdatedData":  "changes",
	"FieldChange":                 "from to",
	"SessionConfigUpdatedData":    "from to",
	"SessionConfigAppliedData":    "commit config had refused",
	"SessionHarnessChangedData":   "sections",
	"HarnessSections":             "model mcp_servers skills plugins effort",
	"LiveMCPServerList":           "values",
	"LiveMCPServer":               "name state scope error tools kind command args env url headers",
	"LiveSkillList":               "values",
	"LiveSkill":                   "name description scope enabled",
	"LivePluginList":              "values",
	"LivePlugin":                  "name version enabled source",
	"StringList":                  "values",
	"StringMap":                   "values",
}

// fill sets every field of a message that is no choice between several.
func fill(m protoreflect.Message) protoreflect.Message {
	value := func(fd protoreflect.FieldDescriptor, v protoreflect.Value) protoreflect.Value {
		switch fd.Kind() {
		case protoreflect.MessageKind:
			if strings.HasPrefix(string(fd.Message().FullName()), "paddock.") {
				fill(v.Message())
			}
			return v
		case protoreflect.StringKind:
			return protoreflect.ValueOfString("the " + string(fd.Name()))
		case protoreflect.BoolKind:
			return protoreflect.ValueOfBool(true)
		case protoreflect.BytesKind:
			return protoreflect.ValueOfBytes([]byte("x"))
		}
		return protoreflect.ValueOfInt64(7)
	}
	for i := range m.Descriptor().Fields().Len() {
		switch fd := m.Descriptor().Fields().Get(i); {
		case fd.ContainingOneof() != nil && !fd.ContainingOneof().IsSynthetic():
		case fd.IsMap():
			m.Mutable(fd).Map().Set(protoreflect.ValueOfString("a").MapKey(), value(fd.MapValue(), m.Mutable(fd).Map().NewValue()))
		case fd.IsList():
			m.Mutable(fd).List().Append(value(fd, m.Mutable(fd).List().NewElement()))
		default:
			m.Set(fd, value(fd, m.NewField(fd)))
		}
	}
	return m
}

func TestWhatTheViewShowsOfAnEvent(t *testing.T) {
	seen := map[string]bool{}
	var compare func(path string, got, want protoreflect.Message)
	compare = func(path string, got, want protoreflect.Message) {
		name, ours := strings.CutPrefix(string(want.Descriptor().FullName()), "paddock.core.v1.")
		fields, known := public[name]
		if seen[name] = ours; !known {
			return
		}
		for i := range want.Descriptor().Fields().Len() {
			fd := want.Descriptor().Fields().Get(i)
			at := path + "." + string(fd.Name())
			switch {
			case slices.Contains(strings.Fields(fields), "-"+string(fd.Name())):
				if got.Has(fd) {
					t.Errorf("%s is for the log alone, and the view has %v", at, got.Get(fd))
				}
			case !slices.Contains(strings.Fields(fields), string(fd.Name())):
				t.Errorf("%s: say in public whether whoever reads the view sees it", at)
			case !want.Has(fd):
			case !got.Get(fd).Equal(want.Get(fd)):
				t.Errorf("%s is %v, in the log %v", at, got.Get(fd), want.Get(fd))
			case fd.IsList() && fd.Message() != nil:
				compare(at, got.Get(fd).List().Get(0).Message(), want.Get(fd).List().Get(0).Message())
			case fd.IsMap() && fd.MapValue().Message() != nil:
				a := protoreflect.ValueOfString("a").MapKey()
				compare(at, got.Get(fd).Map().Get(a).Message(), want.Get(fd).Map().Get(a).Message())
			case !fd.IsMap() && fd.Message() != nil:
				compare(at, got.Get(fd).Message(), want.Get(fd).Message())
			}
		}
	}

	b := newLog()
	b.start()
	b.mainTurn("trn_1", "msg_u1")
	f := b.fold()
	apply := func(data proto.Message) *corev1.Event {
		e := b.ev("session.metadata.updated", "main", "trn_1", `{"changes":{}}`)
		e.Data = corejson.EventData(data)
		if e.Type = corejson.EventType(e.Data); AgentLevel(e.Type) {
			e.SessionId, e.ThreadId, e.TurnId = nil, nil, nil
		}
		f.Apply(e)
		return e
	}
	events := (&corev1.EventData{}).ProtoReflect()
	for i := range events.Descriptor().Fields().Len() {
		fd := events.Descriptor().Fields().Get(i)
		data := events.NewField(fd).Message()
		typ := corejson.EventType(corejson.EventData(data.Interface()))
		if !slices.Contains(typesOf(&publicv1.Item{}), typ) && !slices.Contains(typesOf(&publicv1.Marker{}), typ) {
			continue
		}
		fill(data)
		if d, ok := data.Interface().(*corev1.SessionThreadStartedData); ok {
			d.SpawnedBy = nil
		}
		e := apply(data.Interface())
		var got *corev1.EventData
		if m, ok := f.Marker(e.Id); ok {
			got = m.Data
		} else if it, ok := f.Item("trn_1", e.Id); ok {
			got = it.Data
		} else if m, ok := AgentMarker(e); ok {
			got = m.Data
		}
		compare(typ, got.ProtoReflect().Get(fd).Message(), data)
	}
	contents := (&corev1.Message{}).ProtoReflect().Descriptor().Oneofs().ByName("content").Fields()
	for i := range contents.Len() {
		for kind := range strings.SplitSeq(proto.GetExtension(contents.Get(i).Options(), optionspb.E_Kinds).(string), "|") {
			want := fill((&corev1.Message{}).ProtoReflect())
			fill(want.Mutable(contents.Get(i)).Message())
			m := want.Interface().(*corev1.Message)
			m.Id, m.Kind = "msg_"+kind, kind
			if m.ReplyTo = nil; kind == "assistant.tool_result" {
				m.ReplyTo = &corev1.MessageRef{TurnId: "trn_1", MessageId: "msg_assistant.tool_call"}
			}
			if strings.HasPrefix(kind, "assistant.") {
				apply(&corev1.MessageCreatedData{Message: m, State: stateComplete})
			} else {
				apply(&corev1.MessageQueuedData{Message: m})
			}
			got := &corev1.Message{}
			if it, _ := f.Item("trn_1", cmp.Or(m.ReplyTo.GetMessageId(), m.Id)); m.ReplyTo != nil {
				got = it.GetResult().GetMessage()
			} else {
				got = it.GetMessage()
			}
			compare(kind, got.ProtoReflect(), want)
		}
	}
	for name := range public {
		if !seen[name] {
			t.Errorf("nothing that is shown has a %s", name)
		}
	}
	for name, ours := range seen {
		if _, ok := public[name]; ours && !ok && !strings.Contains(name, "Config") {
			t.Errorf("say in public which fields of a %s whoever reads the view sees", name)
		}
	}
}
