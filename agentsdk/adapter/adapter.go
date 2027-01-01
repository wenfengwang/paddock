// SPDX-License-Identifier: Apache-2.0

// Package adapter defines the contract between the daemon and a harness: one
// process of the harness, opened with all its settings. The types it uses
// are in packages go.paddockai.dev/agentsdk/types and
// go.paddockai.dev/agentsdk/proto/paddock/core/v1.
//
// Only the daemon imports this package; other modules import only package
// types.
package adapter

import (
	"context"
	"errors"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// Adapter is one process of a harness, which runs one conversation. A call
// that the process can no longer take returns ErrEnded; the conversation
// goes on when it is opened again.
type Adapter interface {
	// Set compares what the harness runs with now, puts in force what a
	// running process takes, and writes the rest for the next one. had is
	// what the harness had at each path that it changed or refused: a fact as
	// LiveFacts has it, for env the variables in question as a
	// map[string]*string, nil for nothing. refused has every setting that the
	// harness does not take, each time. reopen says that something of now
	// waits for a new process.
	Set(ctx context.Context, now *corev1.Config) (had map[string]any, refused Refused, reopen bool, err error)

	// Idle says whether nothing runs that a new process would end. It may ask
	// the harness.
	Idle() bool

	// StartTurn has the harness take msgs together in a new turn, Compact has
	// it compact the conversation in one, and Deliver puts msg into the turn
	// that runs. They only write. Each message is answered with a
	// MessageAcceptedData: after the start of the turn that takes it, or with
	// why the harness has not taken it. It has its answer before the turn's
	// end, and before Close returns. ErrEnded says that nothing was written.
	StartTurn(msgs []Message) error
	Compact(msg Message) error
	Deliver(msg Message) error

	// StopTurn stops the main thread's turn, also one whose start is on its
	// way, with the children that run inside it. It returns at once. A turn
	// that the harness does not end, the adapter ends with the process.
	StopTurn()

	// StopThread and StopTask stop a child thread or a task. nil means that
	// the harness took the request, or that nothing of that id runs. A thread
	// that cannot be stopped on its own is ErrUnsupported.
	StopThread(ctx context.Context, threadID string) error
	StopTask(ctx context.Context, taskID string) error

	// AnswerQuestion answers the questions asked in the event with this
	// Request, by the ids of the questions.
	AnswerQuestion(ctx context.Context, requestID string, answers map[string]*corev1.QuestionAnswer) error

	// Facts returns what the harness runs with, as far as it could be read,
	// and why the rest is missing. An empty value says that the harness has
	// none.
	Facts(ctx context.Context) (*corev1.LiveFacts, error)

	// Work returns what the harness says of its threads and tasks now: the
	// main thread, the child threads that it has or had, and the tasks that
	// run. What runs is as the harness has it when it can be asked, not only
	// as it was reported.
	Work(ctx context.Context) (*corev1.LiveWork, error)

	// Close ends the process. A turn that runs then gets no end. Nothing is
	// reported once Close has returned.
	Close() error
}

// Options are what one start of a harness is for.
type Options struct {
	// SystemPrompt is the session's system prompt, or "" for the harness's
	// own.
	SystemPrompt string
	// Conversation is the harness's id of the one to go on with, or nil for
	// a new one.
	Conversation *string
	// Before is the session's last adapter, which has been closed, or nil. The
	// next one knows its child threads: one that goes on is not started again.
	// It also knows what the last one told of the harness's environment, and
	// tells only what has changed.
	Before Adapter
	// Probe starts the harness outside any session, with every hook disabled
	// and no MCP server, so that starting it and reading its lists runs
	// nothing of the agent's.
	Probe bool
	// Report takes what the harness reports, one event after the other. It
	// may be called before the harness is open, and is not called after it is
	// closed. A harness that fails to open has reported the end of all that it
	// had begun. The adapter may hold its lock meanwhile, so Report waits for
	// no call to the adapter.
	Report func(Event)
}

// Message is a message for the harness, with the files that it takes
// natively.
type Message struct {
	*corev1.Message
	Files []types.Attachment
}

// Refused holds why a harness did not take a setting, by its field path:
// "model", "smallModel", "effort", "speed", "permissionMode", "rules", "env",
// and "mcpServers.NAME", "marketplaces.NAME", "plugins.NAME" and
// "skills.NAME". The harness runs with the other settings. An error that is a
// *types.TurnError says that no turn can run, and why.
type Refused map[string]error

// ErrEnded means that the harness process has ended or is about to, and took
// nothing of the call.
var ErrEnded = errors.New("the harness process has ended")

// ErrTurnRunning is the answer to a message for a new turn while the harness
// runs a turn that it began itself.
var ErrTurnRunning = errors.New("a turn of the harness's own is running")

// ErrEffortUnsupported means the model explicitly does not offer this level.
var ErrEffortUnsupported = errors.New("unsupported reasoning effort")
