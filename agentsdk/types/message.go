// SPDX-License-Identifier: Apache-2.0

package types

// Attachment is one file the adapter hands to the harness natively.
type Attachment struct {
	// Path is the file's absolute path in the sandbox.
	Path string
	// MediaType is the sender's media type, one of the adapter's
	// Capabilities.Attachments.
	MediaType string
	// Data is the file's content, which the daemon checked against the
	// digest the message recorded, when its NativeAttachment is Inline;
	// nil otherwise.
	Data []byte
}

// Kind is a business message kind (section 3.2).
type Kind string

const (
	// KindUserText is text from the user: {text}.
	KindUserText Kind = "user.text"
	// KindUserStop is a stop. It is executed through StopTurn,
	// StopThread or StopTask, never passed to StartTurn or Deliver.
	KindUserStop Kind = "user.stop"
	// KindUserCompact is a request to compact the main thread's context: {}.
	// It is passed only to Compact, never to StartTurn or Deliver.
	KindUserCompact Kind = "user.compact"
	// KindAssistantText is what the model says: {text, phase}, where phase
	// (Codex and Native) is the harness's own fact about the message, absent
	// when it reports none.
	KindAssistantText Kind = "assistant.text"
	// KindAssistantReason is reasoning: {text}.
	KindAssistantReason Kind = "assistant.reason"
	// KindAssistantToolCall is a tool call: {tool, rawName, input}.
	KindAssistantToolCall Kind = "assistant.tool_call"
	// KindAssistantToolResult is a tool result: {tool, output, isError,
	// report}; report is the harness's own structured result of the call,
	// unchanged, and absent when the harness reports none.
	KindAssistantToolResult Kind = "assistant.tool_result"
	// KindAssistantPlan is the thread's plan, a full checklist snapshot.
	KindAssistantPlan Kind = "assistant.plan"
	// KindSystem is paddock's notice to the agent: {text, reason}.
	KindSystem Kind = "system"
)

// PlanStatus is the state of one plan entry. A status of the harness that is
// none of these is pending.
type PlanStatus string

const (
	// PlanPending means the entry is not started.
	PlanPending PlanStatus = "pending"
	// PlanInProgress means the entry is being worked on.
	PlanInProgress PlanStatus = "in_progress"
	// PlanCompleted means the entry is done.
	PlanCompleted PlanStatus = "completed"
)
