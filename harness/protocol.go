// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/mcp"
)

type Command struct {
	ID        string                 `json:"id"`
	Op        string                 `json:"op"`
	TurnID    string                 `json:"turnId,omitempty"`
	ThreadID  string                 `json:"threadId,omitempty"`
	TaskID    string                 `json:"taskId,omitempty"`
	Model     string                 `json:"model,omitempty"`
	Effort    string                 `json:"effort,omitempty"`
	Config    *Config                `json:"config,omitempty"`
	Messages  []core.Message         `json:"messages,omitzero"`
	RequestID string                 `json:"requestId,omitempty"`
	Answers   map[string]core.Answer `json:"answers,omitzero"`
}

type Frame struct {
	ID       string         `json:"id,omitempty"`
	Error    string         `json:"error,omitempty"`
	Lost     bool           `json:"lost,omitempty"`
	Refused  bool           `json:"refused,omitempty"`
	Snapshot *core.Snapshot `json:"snapshot,omitempty"`
	Servers  []mcp.Status   `json:"servers,omitzero"`
	Files    []string       `json:"files,omitzero"`
	Event    *core.Event    `json:"-"`
}

type frameFields Frame

type wireFrame struct {
	frameFields
	Event *wireEvent `json:"event,omitempty"`
}

type wireEvent struct {
	ThreadID string          `json:"threadId"`
	TurnID   string          `json:"turnId,omitempty"`
	Type     string          `json:"type"`
	Data     json.RawMessage `json:"data"`
}

type wireTurnEnded struct {
	core.TurnEnded
	Err *wireError `json:"err,omitempty"`
}

type wireError struct {
	Kind       *string `json:"kind,omitempty"`
	Message    string  `json:"message"`
	HTTPStatus *int    `json:"httpStatus,omitempty"`
}

// The type of an event is the name of its Go type with a small first letter.
var eventTypes = map[string]func(json.RawMessage) (core.EventData, error){
	"turnStarted":       decodeEvent[core.TurnStarted],
	"turnEnded":         decodeTurnEnded,
	"modelDelta":        decodeEvent[core.ModelDelta],
	"modelRetrying":     decodeEvent[core.ModelRetrying],
	"modelOutput":       decodeEvent[core.ModelOutput],
	"toolFinished":      decodeEvent[core.ToolFinished],
	"questionAsked":     decodeEvent[core.QuestionAsked],
	"compactionStarted": decodeEvent[core.CompactionStarted],
	"compacted":         decodeEvent[core.Compacted],
	"taskChanged":       decodeEvent[core.TaskChanged],
}

func (f Frame) MarshalJSON() ([]byte, error) {
	w := wireFrame{frameFields: frameFields(f)}
	if e := f.Event; e != nil {
		name := strings.TrimPrefix(fmt.Sprintf("%T", e.Data), "core.")
		name = strings.ToLower(name[:1]) + name[1:]
		if eventTypes[name] == nil {
			return nil, fmt.Errorf("unsupported harness event %T", e.Data)
		}
		var value any = e.Data
		if end, ok := e.Data.(core.TurnEnded); ok {
			value = encodeTurnEnded(end)
		}
		data, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		w.Event = &wireEvent{e.ThreadID, e.TurnID, name, data}
	}
	return json.Marshal(w)
}

func (f *Frame) UnmarshalJSON(data []byte) error {
	var w wireFrame
	if err := json.Unmarshal(data, &w); err != nil {
		return fmt.Errorf("decode harness frame: %w", err)
	}
	if e := w.Event; e != nil {
		decode := eventTypes[e.Type]
		if decode == nil || len(e.Data) == 0 || e.Data[0] != '{' {
			return fmt.Errorf("unknown harness event %q or no data", e.Type)
		}
		v, err := decode(e.Data)
		if err != nil {
			return fmt.Errorf("decode harness event %q: %w", e.Type, err)
		}
		w.frameFields.Event = &core.Event{ThreadID: e.ThreadID, TurnID: e.TurnID, Data: v}
	}
	*f = Frame(w.frameFields)
	return nil
}

func decodeEvent[T core.EventData](data json.RawMessage) (core.EventData, error) {
	var v T
	err := json.Unmarshal(data, &v)
	return v, err
}

func encodeTurnEnded(end core.TurnEnded) wireTurnEnded {
	w := wireTurnEnded{TurnEnded: end}
	var model *core.ModelError
	if errors.As(end.Err, &model) {
		w.Err = &wireError{&model.Kind, model.Message, model.HTTPStatus}
	} else if end.Err != nil {
		w.Err = &wireError{Message: end.Err.Error()}
	}
	return w
}

func decodeTurnEnded(data json.RawMessage) (core.EventData, error) {
	var w wireTurnEnded
	err := json.Unmarshal(data, &w)
	if e := w.Err; e != nil {
		w.TurnEnded.Err = errors.New(e.Message)
		if e.Kind != nil {
			w.TurnEnded.Err = &core.ModelError{Kind: *e.Kind, Message: e.Message, HTTPStatus: e.HTTPStatus}
		}
	}
	return w.TurnEnded, err
}
