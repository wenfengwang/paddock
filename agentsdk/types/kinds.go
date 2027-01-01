// SPDX-License-Identifier: Apache-2.0

package types

// ThreadKind is the kind of a thread (section 2.1).
type ThreadKind string

const (
	// ThreadMain is the session's main thread, the only one that takes user
	// messages.
	ThreadMain ThreadKind = "main"
	// ThreadSubagent is a subagent spawned by a tool call.
	ThreadSubagent ThreadKind = "subagent"
	// ThreadWorkflow is a workflow.
	ThreadWorkflow ThreadKind = "workflow"
	// ThreadWorkflowAgent is an agent inside a workflow.
	ThreadWorkflowAgent ThreadKind = "workflow_agent"
)

// TaskKind is the kind of a task (section 2.1).
type TaskKind string

const (
	// TaskShell is a background shell command.
	TaskShell TaskKind = "shell"
	// TaskMonitor is a watcher that reports what it sees, such as Claude
	// Code's Monitor.
	TaskMonitor TaskKind = "monitor"
	// TaskOther is any other background task.
	TaskOther TaskKind = "other"
)
