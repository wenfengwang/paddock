// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"encoding/json"
	"errors"

	"go.paddockai.dev/agentsdk/internal/adaptercore"
)

// line is one of Claude Code's. A field without a tag is called like its key.
type line struct {
	Type, Subtype, UUID string
	Status, State       string
	RequestID           string `json:"request_id"`
	ParentToolUseID     string `json:"parent_tool_use_id"`
	AgentID             string `json:"agent_id"`

	Error                 json.RawMessage
	Message               lineMessage
	IsReplay, IsSynthetic bool
	IsAPIError            bool                      `json:"is_api_error_message"`
	APIStatus             *int                      `json:"api_error_status"`
	ToolUseResult         json.RawMessage           `json:"tool_use_result"`
	LocalCommand          *struct{ Command string } `json:"local_command_run"`
	LocalOutcome          struct{ Kind string }     `json:"local_command_outcome"`
	blockIndex            *int64

	APIMessageID string `json:"api_message_id"`
	Event        struct {
		Type         string
		Index        *int64
		Message      struct{ ID string }
		ContentBlock blockID `json:"content_block"`
		Delta        struct {
			Type, Text, Thinking string
			StopReason           string `json:"stop_reason"`
		}
		Usage usage
	}

	IsError          bool `json:"is_error"`
	Result           string
	Errors           []string
	StartupFailure   string   `json:"startup_failure_reason"`
	UserMessageUUID  string   `json:"user_message_uuid"`
	UserMessageUUIDs []string `json:"user_message_uuids"`
	StopReason       *string  `json:"stop_reason"`
	TotalCostUSD     *float64 `json:"total_cost_usd"`
	NumTurns         *int64   `json:"num_turns"`
	DurationMs       *int64   `json:"duration_ms"`
	Usage            *usage
	ModelUsage       map[string]struct{ ContextWindow int64 }

	Model, PermissionMode string
	FastState             string `json:"fast_mode_state"`

	CompactResult   string `json:"compact_result"`
	CompactError    string `json:"compact_error"`
	CompactMetadata *struct {
		Trigger string
		Pre     *int64 `json:"pre_tokens"`
		Post    *int64 `json:"post_tokens"`
	} `json:"compact_metadata"`

	Attempt     *int64
	ErrorStatus *int `json:"error_status"`

	ToolUseID   string `json:"tool_use_id"`
	ToolName    string `json:"tool_name"`
	Elapsed     int    `json:"elapsed_time_seconds"`
	CommandUUID string `json:"command_uuid"`

	TaskID                       string `json:"task_id"`
	RunID                        string `json:"run_id"`
	ParentTaskID                 string `json:"parent_task_id"`
	TaskType                     string `json:"task_type"`
	SubagentType                 string `json:"subagent_type"`
	WorkflowName                 string `json:"workflow_name"`
	Description, Prompt, Summary string
	OutputFile                   string `json:"output_file"`
	IsBackgrounded               *bool  `json:"is_backgrounded"`
	Ambient                      bool
	Patch                        struct {
		Status, Error  string
		IsBackgrounded *bool `json:"is_backgrounded"`
	}
	WorkflowProgress []agentProgress `json:"workflow_progress"`
	Tasks            []struct {
		TaskID string `json:"task_id"`
	}

	Request struct {
		Subtype  string
		ToolName string `json:"tool_name"`
		Input    json.RawMessage
		AgentID  string `json:"agent_id"`
		Callback string `json:"callback_id"`
		Reason   string `json:"decision_reason_type"`
	}
	Response struct {
		Subtype, Error string
		RequestID      string `json:"request_id"`
		Response       json.RawMessage
	}
}

type lineMessage struct {
	ID, Model  string
	Content    json.RawMessage
	Usage      *usage
	StopReason string `json:"stop_reason"`
}

type usage struct {
	Input      int64  `json:"input_tokens"`
	Output     int64  `json:"output_tokens"`
	CacheRead  int64  `json:"cache_read_input_tokens"`
	CacheWrite int64  `json:"cache_creation_input_tokens"`
	Total      *int64 `json:"total_tokens"`
}

func (u *usage) input() int64 { return u.Input + u.CacheRead + u.CacheWrite }

type agentProgress struct {
	Type, State, Error               string
	Index                            int64
	Title                            string
	AgentID, AgentType, Label, Model string
	PhaseIndex, Tokens               *int64
	PromptPreview, ResultPreview     string
	Skipped                          bool
}

type blockID struct {
	Type, ID  string
	ToolUseID string `json:"tool_use_id"`
}

type block struct {
	blockID
	Text, Thinking, Name string
	Input, Content       json.RawMessage
	IsError              bool `json:"is_error"`
}

func decode(raw []byte, v any) bool {
	err := json.Unmarshal(raw, v)
	var other *json.UnmarshalTypeError
	return err == nil || errors.As(err, &other)
}

func mustJSON(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}

func ptr[T any](v T) *T { return &v }

var optional, wide = adaptercore.Optional, adaptercore.Wide
