// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/types/known/structpb"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type event struct {
	Type    string
	ID      string
	Success bool
	Error   string
	Data    json.RawMessage

	Method      string
	Title       string
	Placeholder string

	Message json.RawMessage
	Aborted bool

	AssistantMessageEvent struct {
		Type         string
		ContentIndex *int64
		Delta        string
	}

	ToolCallID    string
	PartialResult *struct{ Content []block }

	Reason string
	Result *struct{ TokensBefore *int64 }

	Steering []string

	Attempt      *int64
	ErrorMessage string
}

type message struct {
	Role         string
	Content      json.RawMessage
	Timestamp    int64
	StopReason   string
	ErrorMessage string
	Usage        usage
	ToolCallID   string
	ToolName     string
	IsError      bool
	Details      json.RawMessage
}

type usage struct {
	Input, Output, CacheRead, CacheWrite, TotalTokens int64
	Cost                                              *struct{ Total float64 }
}

type block struct {
	Type      string
	Text      string
	Thinking  string
	ID        string
	Name      string
	Arguments json.RawMessage
}

// run is what the summary of the open turn says, and the message of the model that comes in.
type run struct {
	sum       *corev1.TurnStats
	counted   bool
	used      int64
	errorText string
	base      string // the start of the ids of the message's blocks, or "" between two messages
	named     bool   // something was reported under the message's id
	streamed  bool
}

func newRun() run { return run{sum: &corev1.TurnStats{Usage: &corev1.Usage{}}} }

var consumed = []string{"agent_start", "agent_end", "turn_start", "turn_end", "tool_execution_start", "tool_execution_end", "compaction_start"}

func (a *Adapter) handle(line []byte) {
	var ev event
	var m message
	if json.Unmarshal(line, &ev) != nil || (ev.Type == "message_start" || ev.Type == "message_end") && json.Unmarshal(ev.Message, &m) != nil {
		return
	}
	switch ev.Type {
	case "response":
		r := adaptercore.Reply{Data: ev.Data}
		if !ev.Success {
			r.Err = &adaptercore.Refusal{Message: ev.Error}
		}
		a.Resolve(ev.ID, r)
	case "message_start":
		switch m.Role {
		case "assistant":
			a.startMessage(m.Timestamp)
		case "user":
			a.steerEntered(text(blocks(m.Content), ""))
		}
	case "queue_update":
		a.queueUpdate(ev.Steering)
	case "message_update":
		u := ev.AssistantMessageEvent
		kind := map[string]types.Kind{"text_delta": types.KindAssistantText, "thinking_delta": types.KindAssistantReason}[u.Type]
		if kind != "" && u.Delta != "" && u.ContentIndex != nil && *u.ContentIndex >= 0 && a.run.base != "" {
			a.run.streamed = true
			a.Say(&corev1.MessagePartialData{MessageId: a.blockID(*u.ContentIndex), Kind: string(kind), Text: u.Delta,
				ModelMessageId: a.modelID(), BlockIndex: u.ContentIndex})
		}
	case "message_end":
		switch m.Role {
		case "user", "system":
		case "assistant":
			a.assistantMessage(m)
		case "toolResult":
			a.Say(&corev1.MessageCreatedData{Message: &corev1.Message{Id: m.ToolCallID + "/result", Kind: string(types.KindAssistantToolResult), ReplyTo: adapter.Call(&m.ToolCallID),
				Content: &corev1.Message_ToolResult{ToolResult: &corev1.ToolResultContent{Tool: toolName(m.ToolName), IsError: m.IsError,
					Output: structpb.NewStringValue(text(blocks(m.Content), "\n")), Report: adaptercore.Value(m.Details)}}}})
		default:
			a.passThrough(&ev, line)
		}
	case "tool_execution_update":
		if ev.ToolCallID != "" && ev.PartialResult != nil {
			a.Say(&corev1.MessageProgressData{CallId: ev.ToolCallID, Text: text(ev.PartialResult.Content, "\n")})
		}
	case "agent_settled":
		a.settle(ev.Aborted)
	case "compaction_end":
		if ev.Result == nil || ev.Aborted {
			a.passThrough(&ev, line)
			return
		}
		trigger := types.CompactAuto
		if ev.Reason == "manual" {
			trigger = types.CompactManual
		}
		a.Emit(types.MainThreadID, &corev1.SessionContextCompactedData{Trigger: string(trigger), TokensBefore: ev.Result.TokensBefore})
	case "auto_retry_start":
		a.run.base, a.run.errorText, a.run.sum.StopReason = "", "", nil
		a.Emit(types.MainThreadID, &corev1.SessionErrorRaisedData{Type: string(types.ErrorHarnessFailed), Message: ev.ErrorMessage,
			Retrying: true, Attempt: ev.Attempt})
	case "extension_ui_request":
		a.dialog(&ev, line)
	default:
		if !slices.Contains(consumed, ev.Type) {
			a.passThrough(&ev, line)
		}
	}
}

func (a *Adapter) passThrough(ev *event, line []byte) {
	a.Emit(types.MainThreadID, &corev1.SessionHarnessEmittedData{RawType: ev.Type, Raw: adaptercore.Value(line).GetStructValue()})
}

func (a *Adapter) compacted(r adaptercore.Reply) {
	var d struct{ Usage *usage }
	no, refused := r.Err.(*adaptercore.Refusal)
	switch {
	case refused:
		a.fail(no.Message, "Pi answered the compact command with an error and gave no message.")
	case r.Err == nil:
		if json.Unmarshal(r.Data, &d) == nil && d.Usage != nil {
			a.count(*d.Usage)
			a.run.used = 0
		}
		a.endTurn(nil)
	}
}

// queueUpdate learns under which text Pi queued each steer: Pi expands templates in it.
func (a *Adapter) queueUpdate(steering []string) {
	for _, text := range steering[min(a.queued, len(steering)):] {
		if i := slices.IndexFunc(a.steers, func(s *steer) bool { return !s.queued }); i >= 0 {
			a.steers[i].text, a.steers[i].queued = text, true
		}
	}
	a.queued = len(steering)
}

func (a *Adapter) steerEntered(text string) {
	if i := slices.IndexFunc(a.steers, func(s *steer) bool { return s.queued && s.text == text }); i >= 0 {
		a.Answer(nil, a.steers[i].id)
		a.steers = slices.Delete(a.steers, i, i+1)
	}
}

func (a *Adapter) settle(aborted bool) {
	if a.State != adaptercore.Running || a.settled != nil {
		return
	}
	switch stop, why := a.run.sum.GetStopReason(), a.run.errorText; {
	case stop == "error":
		a.settled = func() { a.fail(why, "Pi ended the run with an error and gave no message.") }
	case aborted || stop == "aborted":
		a.settled = func() { a.fail(why, "Pi aborted the run without a stop.") }
	default:
		a.settled = func() { a.endTurn(nil) }
	}
	a.withdraw()
}

func (a *Adapter) endTurn(cause *types.TurnError) {
	r := a.run
	if window := a.known.Model.ContextWindow; window > 0 && r.used > 0 {
		r.sum.Context = &corev1.ContextUsage{UsedTokens: &r.used, WindowTokens: window}
	}
	if !r.counted {
		r.sum = nil
	}
	a.run, a.settled, a.steers = newRun(), nil, nil
	a.End(cause, r.sum)
}

func (a *Adapter) fail(message, fallback string) {
	cause := &types.TurnError{Type: types.ErrorHarnessFailed, Message: message}
	if strings.TrimSpace(message) == "" {
		cause.Message = fallback
	} else if !a.Stopping() {
		a.Say(&corev1.SessionErrorRaisedData{Type: string(cause.Type), Message: message})
	}
	a.endTurn(cause)
}

// startMessage names a message by its time, which two of them can share.
func (a *Adapter) startMessage(ts int64) {
	a.seq++
	a.run.base, a.run.named, a.run.streamed = "assistant-"+strconv.FormatInt(ts, 10), false, false
	if ts > a.lastTS {
		a.lastTS = ts
		return
	}
	a.dup++
	a.run.base += "." + strconv.Itoa(a.dup)
}

func (a *Adapter) blockID(index int64) string { return a.run.base + "-" + strconv.FormatInt(index, 10) }

func (a *Adapter) modelID() *string {
	a.run.named = true
	id := "m" + strconv.Itoa(a.seq)
	return &id
}

func (a *Adapter) assistantMessage(m message) {
	r := &a.run
	if r.base == "" {
		a.startMessage(m.Timestamp)
	}
	rounds := r.sum.GetRoundTrips() + 1
	r.sum.RoundTrips, r.sum.StopReason, r.errorText = &rounds, adaptercore.Optional(m.StopReason), m.ErrorMessage
	a.count(m.Usage)
	for i, b := range blocks(m.Content) {
		index := int64(i)
		msg := assistantBlock(b, a.blockID(index))
		if msg == nil {
			continue
		}
		created := &corev1.MessageCreatedData{Message: msg, ModelMessageId: a.modelID()}
		if m.Content[0] == '[' || r.streamed {
			created.BlockIndex = &index
		}
		a.Say(created)
	}
	if r.named && m.StopReason != "pending" && strings.TrimSpace(m.StopReason) != "" {
		a.Say(&corev1.SessionModelMessageStoppedData{ModelMessageId: *a.modelID(), StopReason: m.StopReason})
	}
	r.base = ""
}

func (a *Adapter) count(u usage) {
	r := &a.run
	sum := r.sum.Usage
	sum.InputTokens += u.Input
	sum.OutputTokens += u.Output
	sum.CacheReadTokens += u.CacheRead
	sum.CacheWriteTokens += u.CacheWrite
	if u.Cost != nil {
		total := r.sum.GetCostUsd() + u.Cost.Total
		r.sum.CostUsd = &total
	}
	r.counted, r.used = true, cmp.Or(u.TotalTokens, u.Input+u.Output+u.CacheRead+u.CacheWrite, r.used)
}

// blocks reads a message's content, which is a list or, for plain text, a string.
func blocks(raw json.RawMessage) []block {
	var s string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &s) == nil {
		return []block{{Type: "text", Text: s}}
	}
	var out []block
	_ = json.Unmarshal(raw, &out)
	return out
}

func text(list []block, between string) string {
	var parts []string
	for _, b := range list {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, between)
}

func assistantBlock(b block, id string) *corev1.Message {
	switch {
	case b.Type == "text" && b.Text != "":
		return &corev1.Message{Id: id, Kind: string(types.KindAssistantText), Content: &corev1.Message_AssistantText{
			AssistantText: &corev1.AssistantTextContent{Text: b.Text}}}
	case b.Type == "thinking" && b.Thinking != "":
		return &corev1.Message{Id: id, Kind: string(types.KindAssistantReason), Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: b.Thinking}}}
	case b.Type == "toolCall":
		input := cmp.Or(adaptercore.Value(b.Arguments), structpb.NewStructValue(&structpb.Struct{}))
		return &corev1.Message{Id: b.ID, Kind: string(types.KindAssistantToolCall), Content: &corev1.Message_ToolCall{
			ToolCall: &corev1.ToolCallContent{Tool: toolName(b.Name), RawName: b.Name, Input: input}}}
	}
	return nil
}

var toolNames = map[string]string{"bash": "shell", "read": "file_read", "write": "file_write", "edit": "file_edit", "grep": "grep", "find": "glob"}

func toolName(name string) string {
	if strings.HasPrefix(name, "mcp__") {
		return "mcp"
	}
	return cmp.Or(toolNames[name], "other")
}

// dialog takes the questions of our own ask_user tool. Nobody sits at a terminal for the others.
func (a *Adapter) dialog(ev *event, line []byte) {
	switch {
	case ev.Method == "input" && ev.Title == "paddock.ask_user" && a.question(ev):
	case slices.Contains([]string{"select", "confirm", "input", "editor"}, ev.Method):
		if ev.ID != "" {
			a.Process.Send(map[string]any{"type": "extension_ui_response", "id": ev.ID, "cancelled": true})
		}
	case ev.Method != "notify" || !a.serversFailed(ev.Message):
		a.passThrough(ev, line)
	}
}

func (a *Adapter) question(ev *event) bool {
	var call struct{ ToolCallID string }
	asked := &corev1.SessionQuestionAskedData{}
	if json.Unmarshal([]byte(ev.Placeholder), &call) != nil || adaptercore.Decode([]byte(ev.Placeholder), asked) != nil {
		return false
	}
	for _, q := range asked.Questions {
		q.FreeText = q.FreeText || len(q.Options) == 0
	}
	return a.Question(types.MainThreadID, call.ToolCallID, asked, func(answers map[string]*corev1.QuestionAnswer) {
		out := map[string]any{}
		for id, q := range answers {
			out[id] = map[string]any{"optionIds": q.OptionIds, "text": q.Text}
		}
		value, _ := json.Marshal(out)
		a.Process.Send(map[string]any{"type": "extension_ui_response", "id": ev.ID, "value": string(value)})
	})
}

// serversFailed reads the notice in which Pi names the MCP servers that it could not reach, and says whether that is
// all the notice says.
func (a *Adapter) serversFailed(raw json.RawMessage) bool {
	var notice string
	_ = json.Unmarshal(raw, &notice)
	problems, whole := strings.CutPrefix(notice, "MCP servers need attention:\n")
	if !whole {
		return false
	}
	named := false
	for line := range strings.Lines(problems) {
		problem, is := strings.CutPrefix(line, "  ")
		if !is {
			continue
		}
		name, state, _ := strings.Cut(strings.TrimSpace(problem), ": ")
		if why, failed := strings.CutPrefix(state, "failed: "); failed || state == "needs sign-in" {
			a.down[name], named = why, true
		} else {
			whole = false
		}
	}
	servers, err := a.servers()
	if !named || err != nil {
		return false
	}
	a.Changed(&corev1.HarnessSections{McpServers: servers})
	return whole
}
