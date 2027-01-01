// SPDX-License-Identifier: Apache-2.0

// Package core runs a conversation using a host's model, tools and private storage.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Model serves inference for the main thread and any concurrent children.
// Stream delivers ordered live deltas before returning the complete response.
// Request data is read-only. The model must honor cancellation and give
// ownership of its returned output to the harness.
type Model interface {
	Stream(context.Context, Request, func(Delta)) (Response, error)
}

// Request is the context assembled for a single inference.
type Request struct {
	Model, Effort, Instructions string
	Input                       []Item
	Tools                       []Definition
}

// Item is a message, tool call, tool result or private model output. Raw is
// opaque to the harness and only replayed to the model that produced it.
type Item struct {
	Role      string          `json:"role"`
	Text      string          `json:"text"`
	Images    []Image         `json:"images"`
	Call      *Call           `json:"call"`
	Result    *ToolResult     `json:"result"`
	Reasoning bool            `json:"reasoning"`
	Phase     *string         `json:"phase"`
	Index     int64           `json:"index"`
	Raw       json.RawMessage `json:"raw,omitempty"`
}

// Image contains an input image in its original encoding.
type Image struct {
	MediaType string `json:"mediaType"`
	Data      []byte `json:"data"`
}

// Call identifies one requested invocation. Its ID is unique within the
// response and Arguments must encode a single JSON object. The harness checks
// this and runs no call of a response in which one breaks it.
type Call struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// ToolResult pairs an invocation with the output returned to the model.
type ToolResult struct {
	CallID  string `json:"callId"`
	Output  string `json:"output"`
	IsError bool   `json:"isError"`
}

// Definition describes a tool and its argument schema to the model.
type Definition struct {
	Name, Description string
	Parameters        json.RawMessage
}

// Delta is a live fragment of the output item at Index.
type Delta struct {
	Index     int64  `json:"index"`
	Text      string `json:"text"`
	Reasoning bool   `json:"reasoning"`
}

// Response is a complete model step. StopReason is empty if not reported.
type Response struct {
	Output     []Item
	Usage      Usage
	Refused    bool
	StopReason string
}

// Usage counts disjoint token categories reported by the model.
type Usage struct {
	InputTokens      int64 `json:"inputTokens"`
	OutputTokens     int64 `json:"outputTokens"`
	CacheReadTokens  int64 `json:"cacheReadTokens"`
	CacheWriteTokens int64 `json:"cacheWriteTokens"`
}

// ModelInfo describes the limits and supported efforts of a model.
type ModelInfo struct {
	ContextWindow   int64    `json:"contextWindow"`
	MaxInputTokens  int64    `json:"maxInputTokens"`
	MaxOutputTokens int64    `json:"maxOutputTokens"`
	Efforts         []string `json:"efforts"`
}

// ModelError carries a model failure. Kind "context_too_long" identifies
// the only failure that allows splitting a summary request. A Temporary one
// allows sending the same request again, after RetryAfter if that is set.
type ModelError struct {
	Kind       string        `json:"kind"`
	Message    string        `json:"message"`
	HTTPStatus *int          `json:"httpStatus"`
	Temporary  bool          `json:"-"`
	RetryAfter time.Duration `json:"-"`
}

// Error returns the failure message.
func (e *ModelError) Error() string { return e.Message }

// Tools provides the environment of a single thread. NewThread returns
// a new environment for a child, isolated from the parent's tool state.
// Arguments are read-only. A thread can call what Definitions offers it:
// StartShell runs Bash and Run every other tool. Both must honor cancellation.
// StartShell must reject background requests when allowBackground is false.
type Tools interface {
	Definitions(foregroundOnly bool) []Definition
	Run(context.Context, string, json.RawMessage) (string, error)
	StartShell(ctx context.Context, args json.RawMessage, allowBackground bool) (Shell, error)
	NewThread() Tools
}

// Shell is a running command. Output and Cancel are safe while it runs;
// Result is read after Done closes. Cancel must not start another command.
type Shell interface {
	Done() <-chan struct{}
	Cancel()
	Output() TaskOutput
	Result() (string, *int, error)
	Command() string
	Background() bool
}

// TaskOutput is a snapshot of a command's output tail.
type TaskOutput struct {
	Text       string `json:"text"`
	TotalBytes int64  `json:"totalBytes"`
	Truncated  bool   `json:"truncated"`
}

// Store holds private conversation data by opaque key. Concurrent threads
// use distinct keys. Load reports missing keys with fs.ErrNotExist. Save
// atomically replaces a value and returns only after it is durable.
type Store interface {
	Load(context.Context, string) ([]byte, error)
	Save(context.Context, string, []byte) error
}

// Config selects the initial model and instructions. A nonempty ResumeID
// requires an existing conversation. Redact removes secrets from history
// searches. Configuration data must not be mutated while the session runs.
type Config struct {
	ResumeID     string               `json:"resumeId"`
	Model        string               `json:"model"`
	Effort       string               `json:"effort"`
	Models       map[string]ModelInfo `json:"models"`
	Instructions string               `json:"instructions"`
	Skills       []Skill              `json:"skills"`
	Redact       func(string) string  `json:"-"`
}

// Skill supplies instructions and files by relative name.
type Skill struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Files       map[string][]byte `json:"files"`
}

// Message is an incoming user or developer message. ID identifies a pending
// input across retries.
type Message struct {
	ID     string  `json:"id"`
	Role   string  `json:"role"`
	Text   string  `json:"text"`
	Images []Image `json:"images"`
}

// Context reports the selected model's effective input window, automatic
// compaction threshold and last measured usage, if known.
type Context struct {
	WindowTokens    int64  `json:"windowTokens"`
	ThresholdTokens *int64 `json:"thresholdTokens"`
	UsedTokens      *int64 `json:"usedTokens"`
	Compacting      bool   `json:"compacting"`
}

// GeneralPurpose is the child type available through Agent.
const GeneralPurpose = "general-purpose"

// MainThreadID identifies the session's main thread.
const MainThreadID = "main"

// ErrConversationLost signals that the requested conversation cannot be recovered.
var ErrConversationLost = errors.New("conversation lost")

// ErrRefused means that the operation does not apply to the current state.
var ErrRefused = errors.New("operation refused")
