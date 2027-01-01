// SPDX-License-Identifier: Apache-2.0

package core

import "time"

// Event is a fact from one thread. Task updates can arrive outside a turn.
// Event data, including referenced slices, is read-only.
type Event struct {
	ThreadID string    `json:"threadId"`
	TurnID   string    `json:"turnId"`
	Data     EventData `json:"data"`
}

// EventData is one of the execution facts below, always a value, not a pointer.
type EventData interface{ event() }

// Snapshot describes the main conversation, its child threads and shell tasks.
// Model, Effort and Context are those of the main turn that runs, or else of
// the next one.
type Snapshot struct {
	ConversationID string   `json:"conversationId"`
	Model          string   `json:"model"`
	Effort         string   `json:"effort"`
	Context        Context  `json:"context"`
	Threads        []Thread `json:"threads"`
	Tasks          []Task   `json:"tasks"`
}

// Thread describes a child. Successful runs leave an idle thread available for
// SendMessage; failed and stopped threads cannot be resumed.
type Thread struct {
	ID          string     `json:"id"`
	Prompt      string     `json:"prompt"`
	Description string     `json:"description"`
	Model       string     `json:"model"`
	Effort      string     `json:"effort"`
	Background  bool       `json:"background"`
	ReadOnly    bool       `json:"readOnly"`
	SpawnedBy   string     `json:"spawnedBy"`
	State       string     `json:"state"`
	TurnID      string     `json:"turnId"`
	StartedAt   time.Time  `json:"startedAt"`
	EndedAt     *time.Time `json:"endedAt"`
	Usage       *Usage     `json:"usage"`
}

// Task describes one background command and its most recent output.
type Task struct {
	ID        string      `json:"id"`
	Command   string      `json:"command"`
	State     string      `json:"state"`
	StartedAt time.Time   `json:"startedAt"`
	EndedAt   *time.Time  `json:"endedAt"`
	ExitCode  *int        `json:"exitCode"`
	Output    *TaskOutput `json:"output"`
}

// Trigger identifies a task or thread whose completion started a turn.
type Trigger struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Outcome string `json:"outcome"`
}

// TurnStarted marks a turn. Triggers are present only for one that the session
// starts by itself for background results. Child is set only for a child run.
// Via identifies a follow-up call on a previously idle child.
type TurnStarted struct {
	ConversationID string    `json:"conversationId"`
	Context        Context   `json:"context"`
	Triggers       []Trigger `json:"triggers"`
	Via            string    `json:"via"`
	Child          *Thread   `json:"child"`
}

// TurnEnded reports a completed, failed or stopped run. Err is set on failure.
// Pending means that the session starts a turn for background results next.
// Only child runs include Child.
type TurnEnded struct {
	Outcome    string        `json:"outcome"`
	Err        error         `json:"-"`
	Context    Context       `json:"context"`
	Usage      Usage         `json:"usage"`
	StopReason string        `json:"stopReason"`
	RoundTrips int           `json:"roundTrips"`
	Duration   time.Duration `json:"duration"`
	Pending    bool          `json:"pending"`
	Child      *Thread       `json:"child"`
}

// ModelDelta is a live fragment, not a committed output. Step is the ordinal
// of the inference within its turn, including intervening summaries.
type ModelDelta struct {
	Step int `json:"step"`
	Delta
}

// ModelRetrying reports that the request of a step failed for the moment. Its
// deltas are void. The request is sent again as a new step.
type ModelRetrying struct {
	Step    int        `json:"step"`
	Attempt int        `json:"attempt"`
	Err     ModelError `json:"err"`
}

// ModelOutput publishes the complete output of a committed step. A model
// failure can report a stop reason without any output.
type ModelOutput struct {
	Step       int    `json:"step"`
	Output     []Item `json:"output"`
	StopReason string `json:"stopReason"`
}

// ToolFinished publishes a result after its transcript entry is durable.
type ToolFinished struct {
	Name string `json:"name"`
	ToolResult
}

// QuestionAsked pauses an AskUser call until Answer or StopTurn.
type QuestionAsked struct {
	CallID    string     `json:"callId"`
	Questions []Question `json:"questions"`
}

// Question describes the allowed answers to a single prompt.
type Question struct {
	ID          string   `json:"id"`
	Prompt      string   `json:"prompt"`
	Header      *string  `json:"header"`
	Options     []Option `json:"options"`
	MultiSelect bool     `json:"multiSelect"`
	FreeText    bool     `json:"freeText"`
}

// Option is a selectable answer to a question.
type Option struct {
	ID          string  `json:"id"`
	Label       string  `json:"label"`
	Description *string `json:"description"`
}

// Answer contains the choices and optional free text for one question.
// An empty answer makes no selection.
type Answer struct {
	OptionIDs []string `json:"optionIds"`
	Text      *string  `json:"text"`
}

// CompactionStarted reports a summary attempt. Failure ends the turn without
// a Compacted event or a replacement of the previous context.
type CompactionStarted struct {
	Context Context `json:"context"`
}

// Compacted reports a committed summary and its prior measured token count.
type Compacted struct {
	Manual       bool    `json:"manual"`
	Context      Context `json:"context"`
	TokensBefore *int64  `json:"tokensBefore"`
}

// TaskChanged reports a background task starting or ending. Pending means that
// the session starts a turn for background results next.
type TaskChanged struct {
	Task    Task `json:"task"`
	Pending bool `json:"pending"`
}

func (TurnStarted) event()       {}
func (TurnEnded) event()         {}
func (ModelDelta) event()        {}
func (ModelRetrying) event()     {}
func (ModelOutput) event()       {}
func (ToolFinished) event()      {}
func (QuestionAsked) event()     {}
func (CompactionStarted) event() {}
func (Compacted) event()         {}
func (TaskChanged) event()       {}
