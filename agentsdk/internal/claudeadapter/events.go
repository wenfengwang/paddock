// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type call struct {
	thread   string
	name     string
	tool     string
	input    json.RawMessage
	child    string
	answered bool
}

type modelMessage struct {
	id, apiID, requestID string
	line                 string
	open                 map[int64]*openBlock
	shown                bool
	stop                 string
}

type openBlock struct {
	blockID
	sent bool
}

var toolNames = map[string]string{
	"Bash":         "shell",
	"Read":         "file_read",
	"Write":        "file_write",
	"Edit":         "file_edit",
	"MultiEdit":    "file_edit",
	"NotebookEdit": "file_edit",
	"Glob":         "glob",
	"Grep":         "grep",
	"WebFetch":     "web_fetch",
	"WebSearch":    "web_search",
	"web_search":   "web_search",
	"web_fetch":    "web_fetch",
	"Agent":        "subagent",
	"Task":         "subagent",
	"Skill":        "skill",
}

func toolName(raw string) string {
	if n, ok := toolNames[raw]; ok {
		return n
	}
	if rest, ok := strings.CutPrefix(raw, "mcp__"); ok && strings.Contains(rest, "__") {
		return "mcp"
	}
	return "other"
}

func (a *Adapter) handle(raw []byte) {
	var l line
	if !decode(raw, &l) || l.Type == "" {
		return
	}
	if l.Type == "control_response" {
		r := adaptercore.Reply{Data: l.Response.Response}
		if l.Response.Subtype != "success" {
			r.Err = &adaptercore.Refusal{Message: cmp.Or(l.Response.Error, "Claude Code answered "+l.Response.Subtype)}
		}
		a.Resolve(l.Response.RequestID, r)
		return
	}
	id := a.threadOf(l.AgentID, l.ParentToolUseID)
	if l.Type == "tool_progress" {
		id = a.owner(l.ToolUseID)
	}
	if id == "" && l.Type != "system" {
		return
	}
	switch l.Type {
	case "control_request":
		a.requested(l, raw)
	case "control_cancel_request":
		a.DropQuestion(l.RequestID)
	case "command_lifecycle":
		a.lifecycle(l)
	case "stream_event":
		a.say(id, l.ParentToolUseID, a.streamed(id, l)...)
	case "assistant":
		a.assistant(id, l)
	case "user":
		if l.IsReplay {
			a.Answer(nil, l.UUID)
			return
		}
		a.say(id, l.ParentToolUseID, a.userBlocks(l)...)
	case "result":
		a.lost = l.StartupFailure == "resume_target_not_found"
		a.result(l)
	case "tool_progress":
		if l.ToolUseID != "" {
			text := fmt.Sprintf("%s running for %ds", l.ToolName, l.Elapsed)
			a.say(id, "", &corev1.MessageProgressData{CallId: l.ToolUseID, Text: text})
		}
	case "system":
		a.system(id, l, raw)
	case "keep_alive":
	default:
		a.passThrough(l.Type, raw)
	}
}

func (a *Adapter) passThrough(rawType string, raw []byte) {
	a.Emit(types.MainThreadID, &corev1.SessionHarnessEmittedData{
		RawType: rawType, Raw: adaptercore.Value(raw).GetStructValue()})
}

func (a *Adapter) threadOf(id, callID string) string {
	if id == "" && callID == "" {
		return types.MainThreadID
	}
	if c := a.calls[callID]; id == "" && c != nil {
		id = c.child
	}
	if w := a.work[id]; w != nil && (w.ended || w.thread == nil) {
		return ""
	}
	return id
}

func (a *Adapter) owner(callID string) string {
	if c := a.calls[callID]; c != nil {
		if w := a.work[c.thread]; w != nil && w.thread != nil {
			return c.thread
		}
	}
	return types.MainThreadID
}

// say reports what a thread says, in the turn that this begins, or else the main thread's is not said.
func (a *Adapter) say(id, spawnedBy string, all ...proto.Message) (said bool) {
	if id == types.MainThreadID {
		a.begin()
	} else if len(all) > 0 {
		w := a.work[id]
		if w == nil {
			w = a.startThread(id, &corev1.SessionThreadStartedData{Kind: string(types.ThreadSubagent),
				ParentThreadId: ptr(a.owner(spawnedBy)), SpawnedBy: adapter.Call(&spawnedBy)})
		}
		a.openTurn(w, "", "")
	}
	for _, data := range all {
		if id != types.MainThreadID {
			a.Emit(id, data)
		} else if !a.Say(data) {
			return false
		}
	}
	return true
}

func (a *Adapter) system(id string, l line, raw []byte) {
	main := id == types.MainThreadID
	switch l.Subtype {
	case "init":
		a.model = cmp.Or(l.Model, a.model)
		a.mode = cmp.Or(l.PermissionMode, a.mode)
		a.fast = cmp.Or(l.FastState, a.fast)
		a.Changed(&corev1.HarnessSections{Model: optional(l.Model)})
		delete(a.answers, types.MainThreadID)
		a.busy = true
	case "status":
		if main && (l.Status == "requesting" || l.Status == "compacting" || l.CompactResult != "") {
			a.begin()
		}
		if l.Status == "requesting" {
			delete(a.answers, id)
		}
		a.mode = cmp.Or(l.PermissionMode, a.mode)
		a.compacting = l.Status == "compacting"
		if main && l.CompactResult == "failed" && !a.Stopping() {
			a.compactFailed(l.CompactError)
		}
	case "task_started":
		a.workStarted(l)
	case "task_progress", "task_updated", "task_notification":
		a.workChanged(l, raw)
	case "background_tasks_changed":
		a.listChanged(l)
	case "compact_boundary":
		m := l.CompactMetadata
		if m == nil {
			return
		}
		trigger := types.CompactAuto
		if m.Trigger == "manual" {
			trigger = types.CompactManual
		}
		a.lastContext = cmp.Or(m.Post, a.lastContext)
		a.begin()
		a.Emit(types.MainThreadID, &corev1.SessionContextCompactedData{
			Trigger: string(trigger), TokensBefore: m.Pre, TokensAfter: m.Post})
	case "api_retry":
		w := a.work[id]
		if main {
			a.begin()
		} else if w == nil || !w.open {
			return
		}
		delete(a.answers, id)
		text := errorText(l.Error)
		a.Emit(id, &corev1.SessionErrorRaisedData{Type: string(errorType(text, l.ErrorStatus)), Message: text,
			Retrying: true, Attempt: l.Attempt, HttpStatus: wide(l.ErrorStatus)})
	case "thinking_tokens":
	default:
		a.passThrough("system/"+l.Subtype, raw)
	}
}

func (a *Adapter) assistant(id string, l line) {
	main := id == types.MainThreadID
	if main {
		a.begin()
	}
	code := errorText(l.Error)
	if code != "" || l.IsAPIError {
		text, _ := contentText(l.Message.Content)
		if strings.TrimSpace(text) == "" {
			text = cmp.Or(code, "Claude Code reported an API error without a reason.")
		}
		a.raise(id, l.ParentToolUseID,
			&types.TurnError{Type: errorType(code, l.APIStatus), Message: text, HTTPStatus: l.APIStatus})
		if l.IsAPIError {
			return
		}
	}
	if u := l.Message.Usage; main && u != nil {
		a.lastContext = ptr(u.input() + u.Output)
		a.main.model = cmp.Or(l.Message.Model, a.main.model)
	}
	if main && l.LocalCommand != nil && l.LocalCommand.Command == "compact" && l.LocalOutcome.Kind == "failed" {
		text, _ := contentText(l.Message.Content)
		a.compactFailed(text)
	}
	a.say(id, l.ParentToolUseID, a.assistantBlocks(id, l)...)
	if w := a.work[id]; w != nil && w.thread.Kind == string(types.ThreadSubagent) && l.Message.Model != "<synthetic>" {
		w.facts.Model = cmp.Or(optional(l.Message.Model), w.facts.Model)
	}
}

func (a *Adapter) raise(id, spawnedBy string, cause *types.TurnError) {
	ev := &corev1.SessionErrorRaisedData{
		Type: string(cause.Type), Message: cause.Message, HttpStatus: wide(cause.HTTPStatus)}
	if id == types.MainThreadID {
		a.main.runErr = cause
		a.Emit(id, ev)
	} else {
		a.say(id, spawnedBy, ev)
		a.work[id].err = cause
	}
}

func (a *Adapter) compactFailed(text string) {
	text = cmp.Or(text, "compaction failed")
	a.raise(types.MainThreadID, "", &types.TurnError{Type: types.ErrorHarnessFailed, Message: text})
	if a.main.compact {
		a.main.refused = a.main.runErr
	}
}

func errorType(field string, status *int) types.ErrorType {
	if t := adaptercore.StatusType(status); t != types.ErrorHarnessFailed {
		return t
	}
	switch field {
	case "rate_limit":
		return types.ErrorRateLimited
	case "overloaded", "server_error":
		return types.ErrorModelUnavailable
	case "authentication_failed", "oauth_org_not_allowed", "account_on_hold", "verification_required", "billing_error",
		"cloud_credential_error":
		return types.ErrorAuthFailed
	}
	return types.ErrorHarnessFailed
}

func errorText(raw json.RawMessage) string {
	var text string
	if len(raw) == 0 || json.Unmarshal(raw, &text) == nil {
		return text
	}
	var obj struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	}
	_ = json.Unmarshal(raw, &obj)
	return cmp.Or(obj.Message, obj.Type, string(raw))
}

func blocksOf(content json.RawMessage) []block {
	var blocks []block
	if json.Unmarshal(content, &blocks) != nil {
		return nil
	}
	return blocks
}

func contentText(content json.RawMessage) (text string, whole bool) {
	if json.Unmarshal(content, &text) == nil {
		return text, true
	}
	var parts []string
	blocks := blocksOf(content)
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n"), blocks != nil && len(parts) == len(blocks)
}

func (a *Adapter) assistantBlocks(id string, l line) []proto.Message {
	m := a.modelMessageOf(id, l)
	blocks := blocksOf(l.Message.Content)
	var out []proto.Message
	for i, b := range blocks {
		msg := &corev1.Message{Id: l.UUID + ":" + strconv.Itoa(i)}
		text := b.Type == "text" || b.Type == "thinking"
		switch {
		case b.Type == "text":
			msg.Kind = string(types.KindAssistantText)
			msg.Content = &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: b.Text}}
		case b.Type == "thinking":
			msg.Kind = string(types.KindAssistantReason)
			msg.Content = &corev1.Message_Text{Text: &corev1.TextContent{Text: b.Thinking}}
		case b.Type == "tool_use" || b.Type == "server_tool_use":
			c := a.callOf(b.ID)
			*c = call{thread: id, name: b.Name, tool: toolName(b.Name), input: b.Input, child: c.child}
			msg.Id, msg.Kind = b.ID, string(types.KindAssistantToolCall)
			msg.Content = &corev1.Message_ToolCall{ToolCall: &corev1.ToolCallContent{Tool: c.tool, RawName: c.name,
				Input: cmp.Or(adaptercore.Value(b.Input), structpb.NewStructValue(&structpb.Struct{}))}}
		case strings.HasSuffix(b.Type, "_tool_result") && b.ToolUseID != "":
			msg = a.toolResult(msg.Id, b, nil)
		default:
			continue
		}
		created := &corev1.MessageCreatedData{Message: msg}
		if m != nil && m.apiID != "" {
			created.ModelMessageId = ptr(m.id)
		}
		if m != nil && m.open != nil {
			var key *string
			if len(blocks) == 1 || b.ID != "" || b.ToolUseID != "" {
				created.BlockIndex, key = m.match(b.blockID, text)
			}
			if key != nil {
				msg.Id = *key
			}
		} else if len(blocks) == 1 && l.blockIndex != nil && *l.blockIndex >= 0 {
			created.BlockIndex = l.blockIndex
		}
		out = append(out, created)
	}
	return m.withStop(out, l.Message.StopReason)
}

func (a *Adapter) userBlocks(l line) []proto.Message {
	var results []int
	blocks := blocksOf(l.Message.Content)
	for i, b := range blocks {
		if b.Type == "tool_result" && b.ToolUseID != "" {
			results = append(results, i)
		}
	}
	if len(results) != 1 {
		l.ToolUseResult = nil
	}
	var out []proto.Message
	for _, i := range results {
		b := blocks[i]
		c := a.calls[b.ToolUseID]
		out = append(out, &corev1.MessageCreatedData{Message: a.toolResult(l.UUID+":"+strconv.Itoa(i), b, l.ToolUseResult)})
		if c != nil && !b.IsError && (c.name == "TaskCreate" || c.name == "TaskUpdate") {
			out = append(out, &corev1.MessageCreatedData{Message: &corev1.Message{Id: b.ToolUseID + "/plan",
				Kind: string(types.KindAssistantPlan), Content: &corev1.Message_Plan{Plan: a.checklist()}}})
		}
	}
	return out
}

func (a *Adapter) toolResult(id string, b block, report json.RawMessage) *corev1.Message {
	c := a.calls[b.ToolUseID]
	if c == nil {
		c = &call{tool: "other"}
	}
	c.answered = true
	if c.child == "" {
		delete(a.calls, b.ToolUseID)
	}
	output := adaptercore.Value(b.Content)
	if text, whole := contentText(b.Content); whole || len(b.Content) == 0 {
		output = structpb.NewStringValue(text)
	}
	var failed struct{ Type string }
	_ = json.Unmarshal(b.Content, &failed)
	result := &corev1.ToolResultContent{Tool: c.tool, Output: output,
		IsError: b.IsError || failed.Type == b.Type+"_error", Report: adaptercore.Value(report)}
	return &corev1.Message{Id: id, Kind: string(types.KindAssistantToolResult), ReplyTo: adapter.Call(&b.ToolUseID),
		Content: &corev1.Message_ToolResult{ToolResult: result}}
}

// checklist is the task list that Claude Code changed last, which it keeps as a file for each task.
func (a *Adapter) checklist() *corev1.PlanContent {
	type task struct {
		ID              int `json:",string"`
		Subject, Status string
	}
	var list string
	var changed time.Time
	lists, _ := os.ReadDir(a.homeFile("tasks"))
	for _, l := range lists {
		if info, err := l.Info(); err == nil && info.ModTime().After(changed) {
			list, changed = l.Name(), info.ModTime()
		}
	}
	var tasks []task
	files, _ := filepath.Glob(a.homeFile("tasks", list, "*.json"))
	for _, path := range files {
		var t task
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &t) == nil {
			tasks = append(tasks, t)
		}
	}
	slices.SortFunc(tasks, func(x, y task) int { return x.ID - y.ID })
	plan := &corev1.PlanContent{}
	for _, t := range tasks {
		plan.Items = append(plan.Items, &corev1.PlanItem{Text: t.Subject, Status: t.Status})
	}
	return plan
}

func (a *Adapter) newModelMessage(thread, apiID, requestID string) *modelMessage {
	a.modelSeq++
	m := &modelMessage{id: "m" + strconv.FormatUint(a.modelSeq, 10), apiID: apiID, requestID: requestID}
	a.answers[thread] = m
	return m
}

func (m *modelMessage) key(index int64) string { return m.line + ":" + strconv.FormatInt(index, 10) }

func (m *modelMessage) withStop(out []proto.Message, reason string) []proto.Message {
	if m == nil || m.apiID == "" || m.shown && m.stop != "" {
		return out
	}
	m.shown = m.shown || len(out) != 0
	if m.stop == "" && strings.TrimSpace(reason) != "" {
		m.stop = reason
	}
	if m.shown && m.stop != "" {
		out = append(out, &corev1.SessionModelMessageStoppedData{ModelMessageId: m.id, StopReason: m.stop})
	}
	return out
}

func (a *Adapter) streamed(thread string, l line) []proto.Message {
	ev := l.Event
	if ev.Type == "message_start" {
		delete(a.answers, thread)
		if l.APIMessageID == "" || ev.Message.ID == "" || l.APIMessageID == ev.Message.ID {
			m := a.newModelMessage(thread, cmp.Or(l.APIMessageID, ev.Message.ID), "")
			m.line, m.open = cmp.Or(l.UUID, m.id), map[int64]*openBlock{}
		}
		return nil
	}
	m := a.answers[thread]
	if m == nil || m.open == nil || l.APIMessageID != "" && l.APIMessageID != m.apiID {
		return nil
	}
	if u := ev.Usage; ev.Type == "message_delta" && thread == types.MainThreadID && u.input() > 0 {
		a.lastContext = ptr(u.input() + u.Output)
	}
	switch {
	case ev.Type == "message_stop":
		delete(a.answers, thread)
	case ev.Type == "message_delta" && l.APIMessageID != "":
		return m.withStop(nil, ev.Delta.StopReason)
	case ev.Index == nil || *ev.Index < 0:
	case ev.Type == "content_block_start":
		m.open[*ev.Index] = &openBlock{blockID: ev.ContentBlock}
	case ev.Type == "content_block_stop":
		delete(m.open, *ev.Index)
	case ev.Type == "content_block_delta" && m.open[*ev.Index] != nil:
		b := m.open[*ev.Index]
		d := &corev1.MessagePartialData{MessageId: m.key(*ev.Index), BlockIndex: ev.Index}
		switch {
		case b.Type == "text" && ev.Delta.Type == "text_delta":
			d.Kind, d.Text = string(types.KindAssistantText), ev.Delta.Text
		case b.Type == "thinking" && ev.Delta.Type == "thinking_delta":
			d.Kind, d.Text = string(types.KindAssistantReason), ev.Delta.Thinking
		}
		if d.Text == "" {
			return nil
		}
		b.sent = true
		if m.apiID != "" {
			d.ModelMessageId = ptr(m.id)
		}
		return m.withStop([]proto.Message{d}, "")
	}
	return nil
}

func (a *Adapter) modelMessageOf(thread string, l line) *modelMessage {
	if errorText(l.Error) != "" || l.Message.Model == "<synthetic>" || l.LocalCommand != nil ||
		l.IsReplay || l.IsSynthetic {
		return nil
	}
	m := a.answers[thread]
	if m != nil && m.open != nil {
		if m.apiID != l.Message.ID || m.requestID != "" && l.RequestID != "" && l.RequestID != m.requestID {
			return nil
		}
		m.requestID = cmp.Or(l.RequestID, m.requestID)
		return m
	}
	if l.Message.ID == "" || l.RequestID == "" {
		return nil
	}
	if m == nil || l.Message.ID != m.apiID || l.RequestID != m.requestID {
		m = a.newModelMessage(thread, l.Message.ID, l.RequestID)
	}
	return m
}

func (m *modelMessage) match(b blockID, text bool) (index *int64, key *string) {
	if strings.HasSuffix(b.Type, "tool_use") && b.ID == "" {
		return nil, nil
	}
	for i, o := range m.open {
		if o.blockID != b {
			continue
		}
		if index != nil {
			return nil, nil
		}
		index = ptr(i)
	}
	if index == nil {
		return nil, nil
	}
	if text && m.open[*index].sent {
		key = ptr(m.key(*index))
	}
	delete(m.open, *index)
	return index, key
}
