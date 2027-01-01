// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestEventType(t *testing.T) {
	for _, tc := range []struct {
		name           protoreflect.Name
		jsonName, want string
	}{
		{"agent_lifecycle_created", "agentLifecycleCreated", "agent.lifecycle.created"},
		{"agent_sandbox_rolled_back", "agentSandboxRolledBack", "agent.sandbox.rolled_back"},
		{"session_question_answered", "sessionQuestionAnswered", "session.question.answered"},
		{"session_model_message_stopped", "session.model_message.stopped", "session.model_message.stopped"},
		{"message_queued", "messageQueued", "message.queued"},
	} {
		if got, err := eventType(tc.name, tc.jsonName); err != nil || got != tc.want {
			t.Errorf("eventType(%s, %s) = %s, %v, want %s", tc.name, tc.jsonName, got, err, tc.want)
		}
	}
	if _, err := eventType("session_model_message_stopped", "session.message.stopped"); err == nil {
		t.Error("accepted an event type that does not identify its case")
	}
}

func TestNames(t *testing.T) {
	for in, want := range map[string]string{
		"agentId":          "AgentID",
		"mcpServers":       "MCPServers",
		"costUsd":          "CostUSD",
		"harnessSessionId": "HarnessSessionID",
		"url":              "URL",
		"replyTo":          "ReplyTo",
		"optionIds":        "OptionIDs",
	} {
		if got := goName(in); got != want {
			t.Errorf("goName(%s) = %s, want %s", in, got, want)
		}
	}
	if got, want := camel("assistant.tool_call"), "AssistantToolCall"; got != want {
		t.Errorf("camel(assistant.tool_call) = %s, want %s", got, want)
	}
}

func TestNullOf(t *testing.T) {
	s := nullOf(newObj().set("type", "string").set("enum", []any{"a", "b"}))
	b, err := encodeJSON(s)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(strings.Fields(string(b)), "")
	if want := `{"type":["string","null"],"enum":["a","b",null]}`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	r := nullOf(newObj().set("$ref", "#/X"))
	if _, ok := r.get("anyOf"); !ok {
		t.Errorf("a nullable $ref is not anyOf: %v", r.keys)
	}
	if v := nullOf(newObj()); len(v.keys) != 0 {
		t.Errorf("any value made nullable changed: %v", v.keys)
	}
}

func TestOrderedYAML(t *testing.T) {
	b, err := encodeYAML(newObj().set("b", 1).set("a", []any{"x", true, nil}))
	if err != nil {
		t.Fatal(err)
	}
	if want := "b: 1\na:\n  - x\n  - true\n  - null\n"; string(b) != want {
		t.Errorf("got %q, want %q", b, want)
	}
}

func TestConstName(t *testing.T) {
	for in, want := range map[string]string{
		"message_id_exists": "MessageIDExists",
		"api":               "API",
		"claude-code":       "ClaudeCode",
		"user.tool_result":  "UserToolResult",
	} {
		if got := constName(in); got != want {
			t.Errorf("constName(%s) = %s, want %s", in, got, want)
		}
	}
}
