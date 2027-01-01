// SPDX-License-Identifier: Apache-2.0

package types

// MainThreadID is the id of every session's main thread (section 2.1). Every
// other thread uses the harness's own id.
const MainThreadID = "main"

// Origin says who started a main-thread turn (section 2.1).
type Origin string

const (
	// OriginUser is a turn StartTurn started with user messages.
	OriginUser Origin = "user"
	// OriginHarness is a turn the harness started by itself, for example
	// after a child thread or task ended.
	OriginHarness Origin = "harness"
	// OriginSystem is a turn StartTurn started with only a system message:
	// paddock's continuation after an interruption (section 4.5).
	OriginSystem Origin = "system"
)

// TriggerKind is what a turn of the harness's own was started by.
type TriggerKind string

const (
	// TriggerThread points to a child thread.
	TriggerThread TriggerKind = "thread"
	// TriggerTask points to a task.
	TriggerTask TriggerKind = "task"
)

// TurnError is the error a turn failed with.
type TurnError struct {
	// Type is one of the shared error types (section 4.2), from the
	// harness's typed signal; ErrorHarnessFailed when it reports none.
	Type ErrorType
	// Message says what went wrong; never empty. It is the harness's error
	// text, unchanged; where the harness gave none, the adapter's account of
	// what it saw, such as the process exit status or signal.
	Message string
	// HTTPStatus is the model API's HTTP status. nil when the harness does
	// not report it.
	HTTPStatus *int
}

// Error returns the reported cause without additional context.
func (e *TurnError) Error() string { return e.Message }

// CompactTrigger says what started a compaction.
type CompactTrigger string

const (
	// CompactAuto is a compaction the harness started when the context
	// filled up.
	CompactAuto CompactTrigger = "auto"
	// CompactManual is a compaction someone asked for, either a
	// user.compact turn (Compact) or a harness command sent as text
	// (Claude Code's /compact), and it is inside that turn.
	CompactManual CompactTrigger = "manual"
)
