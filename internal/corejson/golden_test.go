// SPDX-License-Identifier: AGPL-3.0-only

package corejson

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

var jsonBlock = regexp.MustCompile("(?s)```json\n(.*?)```")

func coreModelExamples(t *testing.T) [][]byte {
	t.Helper()
	doc, err := os.ReadFile("../../design/spec/261-core-model.md")
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for _, m := range jsonBlock.FindAllSubmatch(doc, -1) {
		out = append(out, m[1])
	}
	return out
}

func userText(id string) *corev1.Message {
	return &corev1.Message{
		Id:       id,
		Kind:     "user.text",
		Content:  &corev1.Message_Text{Text: &corev1.TextContent{Text: "Fix the login bug"}},
		Metadata: &structpb.Struct{},
	}
}

// goldenMessages holds one generated value per JSON example of 261, in the
// order the examples appear.
func goldenMessages() []proto.Message {
	return []proto.Message{
		userText("msg_01JEXAMPLE"),
		&corev1.Event{
			Id:        "evt_01JEXAMPLE0000000000000000",
			Seq:       1042,
			Type:      "session.config.updated",
			AgentId:   "agt_01JEXAMPLE",
			SessionId: proto.String("ses_01JEXAMPLE"),
			Actor: &corev1.Actor{
				Kind: "user",
				Id:   proto.String("usr_01JEXAMPLE"),
				Name: proto.String("ada"),
			},
			OccurredAt: "2026-12-03T10:00:00.120Z",
			RecordedAt: "2026-12-03T10:00:00.350Z",
			Data: &corev1.EventData{Data: &corev1.EventData_SessionConfigUpdated{
				SessionConfigUpdated: &corev1.SessionConfigUpdatedData{
					From: &corev1.LayerConfig{},
					To:   &corev1.LayerConfig{Model: proto.String("claude-opus-5-5")},
				},
			}},
		},
		&corev1.SessionConfigAppliedData{
			Commit: "63ee660b1f0c4c1e9a5d7f28b3e64a90cd12ef34",
			Config: &corev1.Config{
				Model:      proto.String("claude-opus-5-5"),
				McpServers: []*corev1.MCPServerConfig{{Name: "github", Kind: "http", Url: "https://mcp.example.com/github", Enabled: true}},
			},
			Had: map[string]*structpb.Value{"mcpServers.github": structpb.NewNullValue(), "model": structpb.NewStringValue("claude-sonnet-5-5")},
		},
		&corev1.SessionTurnEndedData{
			Outcome: "failed",
			Reason:  proto.String("model_unavailable"),
			Error:   &corev1.HarnessError{Type: "model_unavailable", Message: "overloaded", HttpStatus: proto.Int64(529)},
			Summary: &corev1.TurnStats{
				Usage:      &corev1.Usage{InputTokens: 1200, OutputTokens: 340},
				DurationMs: proto.Int64(8200),
				Context:    &corev1.ContextUsage{UsedTokens: proto.Int64(45000), WindowTokens: 200000},
			},
		},
		&corev1.SessionRunEndedData{
			Subtype:    "success",
			IsError:    proto.Bool(false),
			Text:       proto.String("Fixed the login bug and added a test."),
			Usage:      &corev1.Usage{InputTokens: 5200, OutputTokens: 860, CacheReadTokens: 41000, CacheWriteTokens: 1200},
			CostUsd:    proto.Float64(0.0841),
			DurationMs: proto.Int64(48210),
		},
		&corev1.MessageQueuedData{Message: userText("msg_…")},
		&corev1.MessageCreatedData{
			Message: &corev1.Message{
				Id:   "msg_…",
				Kind: "assistant.tool_call",
				Content: &corev1.Message_ToolCall{ToolCall: &corev1.ToolCallContent{
					Tool:    "shell",
					RawName: "Bash",
					Input:   structpb.NewStructValue(&structpb.Struct{}),
				}},
				Metadata: &structpb.Struct{},
			},
			State:          "complete",
			ModelMessageId: proto.String("m1"),
			BlockIndex:     proto.Int64(0),
		},
	}
}

func TestGoldenCoreModelExamples(t *testing.T) {
	examples := coreModelExamples(t)
	messages := goldenMessages()
	if len(examples) != len(messages) {
		t.Fatalf("261 has %d JSON examples, the golden test covers %d", len(examples), len(messages))
	}
	for i, example := range examples {
		want := new(bytes.Buffer)
		if err := json.Compact(want, example); err != nil {
			t.Fatalf("example %d: %v", i, err)
		}
		msg := messages[i]
		got, err := Marshal(msg)
		if err != nil {
			t.Fatalf("example %d: marshal: %v", i, err)
		}
		if !bytes.Equal(got, want.Bytes()) {
			t.Errorf("example %d (%T):\n got %s\nwant %s", i, msg, got, want.Bytes())
		}
		back := msg.ProtoReflect().New().Interface()
		if err := Unmarshal(example, back); err != nil {
			t.Fatalf("example %d: unmarshal: %v", i, err)
		}
		if !proto.Equal(back, msg) {
			t.Errorf("example %d (%T): decoded\n %v\nwant %v", i, msg, back, msg)
		}
	}
}
