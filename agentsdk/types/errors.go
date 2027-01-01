// SPDX-License-Identifier: Apache-2.0

package types

import "errors"

// Outcome is how a turn, thread or task ended (sections 2.1 and 4.1).
type Outcome string

const (
	// OutcomeCompleted means it ended normally.
	OutcomeCompleted Outcome = "completed"
	// OutcomeStopped means a stop ended it.
	OutcomeStopped Outcome = "stopped"
	// OutcomeFailed means it ended with an error.
	OutcomeFailed Outcome = "failed"
	// OutcomeInterrupted means the system cut off a main-thread turn. Only
	// the daemon uses it; the adapter never reports it.
	OutcomeInterrupted Outcome = "interrupted"
)

// ErrorType is one of the shared error types in section 4.2.
type ErrorType string

const (
	// ErrorModelUnavailable is model_unavailable (section 4.2).
	ErrorModelUnavailable ErrorType = "model_unavailable"
	// ErrorRateLimited is rate_limited (section 4.2).
	ErrorRateLimited ErrorType = "rate_limited"
	// ErrorAuthFailed is auth_failed (section 4.2).
	ErrorAuthFailed ErrorType = "auth_failed"
	// ErrorContextTooLong is context_too_long (section 4.2).
	ErrorContextTooLong ErrorType = "context_too_long"
	// ErrorHarnessFailed is harness_failed (section 4.2).
	ErrorHarnessFailed ErrorType = "harness_failed"
)

// ErrConversationLost means that the harness cannot go on with the
// conversation that it was opened for (section 4.5).
var ErrConversationLost = errors.New("conversation lost")

// ErrPermissionModeUnsupported means that the harness cannot run the
// permission mode (section 6.5).
var ErrPermissionModeUnsupported = errors.New("permission mode unsupported")

// ErrUnsupported means that the harness has no way to do it, such as a small
// model on Codex, rules on Pi or StopThread on a Claude Code workflow agent.
var ErrUnsupported = errors.New("unsupported")

// RefusedError is the answer to a message that the harness does not take at
// this moment. The message stays queued for the next turn (section 3.4).
type RefusedError struct {
	// Reason is the harness's reason, for example that the turn cannot be
	// steered during a review or a compaction.
	Reason string
}

// Error returns the refusal as text.
func (e *RefusedError) Error() string { return "refused: " + e.Reason }
