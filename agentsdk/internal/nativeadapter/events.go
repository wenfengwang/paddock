// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
)

func (a *Adapter) handle(line []byte) {
	var f harness.Frame
	if json.Unmarshal(line, &f) != nil {
		return
	}
	r := adaptercore.Reply{Data: line}
	switch {
	case f.Event != nil:
		a.event(f.ID, *f.Event)
		return
	case f.Refused && f.ID == a.start:
		return
	case f.Lost:
		r.Err = types.ErrConversationLost
	case f.Refused:
		r.Err = &types.RefusedError{Reason: f.Error}
	case f.Error != "":
		r.Err = errors.New(f.Error)
	}
	a.Resolve(f.ID, r)
}

// event takes a report of the harness. With an id it is the answer to that call.
func (a *Adapter) event(id string, e core.Event) {
	switch v := e.Data.(type) {
	case core.TurnStarted:
		if e.ThreadID == types.MainThreadID {
			a.begin(id, e.TurnID, v)
		} else {
			a.beginChild(e, v)
		}
	case core.TurnEnded:
		a.end(e.ThreadID, v)
	case core.TaskChanged:
		a.task(v)
	case core.ModelDelta:
		s := a.step(e.ThreadID, v.Step)
		s.told = a.say(e.ThreadID, &corev1.MessagePartialData{MessageId: s.block(v.Index), Kind: textKind(v.Reasoning), Text: v.Text,
			ModelMessageId: &s.id, BlockIndex: &v.Index}) || s.told
	case core.ModelRetrying:
		raised, attempt := errorRaised(turnError(&v.Err)), int64(v.Attempt)
		raised.Retrying, raised.Attempt = true, &attempt
		a.say(e.ThreadID, raised)
	case core.ModelOutput:
		a.output(e, v)
	case core.ToolFinished:
		call := callID(e, v.CallID)
		a.say(e.ThreadID, &corev1.MessageCreatedData{Message: &corev1.Message{Id: rand.Text(), Kind: string(types.KindAssistantToolResult), ReplyTo: adapter.Call(&call),
			Content: &corev1.Message_ToolResult{ToolResult: &corev1.ToolResultContent{Tool: toolName(v.Name), Output: structpb.NewStringValue(v.Output), IsError: v.IsError}}}})
	case core.QuestionAsked:
		a.question(e, v)
	case core.Compacted:
		trigger := types.CompactAuto
		if v.Manual {
			trigger = types.CompactManual
		}
		a.say(e.ThreadID, &corev1.SessionContextCompactedData{Trigger: string(trigger), TokensBefore: v.TokensBefore})
	}
}

// begin takes a main turn. One of the harness's own takes the place of the turn that was asked for.
func (a *Adapter) begin(id, turn string, v core.TurnStarted) {
	if a.State == adaptercore.Running {
		return
	}
	if id != a.start {
		a.Resolve(a.start, adaptercore.Reply{Err: adapter.ErrTurnRunning})
	}
	a.turn, a.waking, a.Conversation = turn, false, v.ConversationID
	started := &corev1.SessionTurnStartedData{HarnessTurnId: &turn}
	for _, t := range v.Triggers {
		started.Triggers = append(started.Triggers, &corev1.Trigger{Kind: t.Kind, Id: t.ID, Outcome: t.Outcome})
	}
	a.Begin(started)
	a.Resolve(id, adaptercore.Reply{})
}

func (a *Adapter) beginChild(e core.Event, v core.TurnStarted) {
	w := a.work[e.ThreadID]
	if w == nil && v.Child != nil {
		w = &work{child: true, state: idle}
		a.work[e.ThreadID] = w
		a.Emit(e.ThreadID, &corev1.SessionThreadStartedData{Kind: string(types.ThreadSubagent), ParentThreadId: proto.String(types.MainThreadID),
			SpawnedBy: adapter.Call(&v.Child.SpawnedBy), AgentType: proto.String(core.GeneralPurpose), Description: adaptercore.Optional(v.Child.Description),
			Prompt: &v.Child.Prompt, Background: &v.Child.Background})
	}
	if w != nil && w.state == idle {
		w.state = running
		a.Emit(e.ThreadID, &corev1.SessionTurnStartedData{HarnessTurnId: &e.TurnID, Via: adapter.Call(&v.Via)})
	}
}

// end takes the end of a turn. A child is idle then, or has ended with a turn that did not complete.
func (a *Adapter) end(thread string, v core.TurnEnded) {
	delete(a.steps, thread)
	a.waking = a.waking || v.Pending
	trips, ms := int64(v.RoundTrips), v.Duration.Milliseconds()
	sum := &corev1.TurnStats{StopReason: adaptercore.Optional(v.StopReason), RoundTrips: &trips, DurationMs: &ms,
		Usage: usage(&v.Usage), Context: &corev1.ContextUsage{UsedTokens: v.Context.UsedTokens, WindowTokens: v.Context.WindowTokens}}
	ended := &corev1.SessionTurnEndedData{Outcome: v.Outcome, Summary: sum}
	var cause *types.TurnError
	switch types.Outcome(v.Outcome) {
	case types.OutcomeFailed:
		cause = turnError(v.Err)
		ended.Error = adapter.Failed(cause)
		a.say(thread, errorRaised(cause))
	case types.OutcomeStopped:
		cause = &types.TurnError{Type: types.ErrorHarnessFailed, Message: "Native stopped the turn without a stop request."}
	}
	if thread == types.MainThreadID {
		a.End(cause, sum)
		return
	}
	if !a.runs(thread) {
		return
	}
	a.Emit(thread, ended)
	if a.work[thread].state = idle; cause != nil {
		a.work[thread].state = v.Outcome
		a.Emit(thread, &corev1.SessionThreadEndedData{Outcome: v.Outcome})
	}
}

func (a *Adapter) task(v core.TaskChanged) {
	a.waking = a.waking || v.Pending
	t, w := v.Task, a.work[v.Task.ID]
	switch {
	case t.State == running && w == nil:
		a.work[t.ID] = &work{state: running}
		a.Emit(types.MainThreadID, &corev1.SessionTaskStartedData{TaskId: t.ID, Kind: string(types.TaskShell), Command: &t.Command})
	case t.State != running && a.runs(t.ID):
		w.state = t.State
		a.Emit(types.MainThreadID, &corev1.SessionTaskEndedData{
			TaskId: t.ID, Outcome: t.State, ExitCode: adaptercore.Wide(t.ExitCode), Output: output(t.Output)})
	}
}

// say reports something of a turn that runs.
func (a *Adapter) say(thread string, data proto.Message) bool {
	if thread == types.MainThreadID {
		return a.Say(data)
	}
	if a.runs(thread) {
		a.Emit(thread, data)
	}
	return a.runs(thread)
}

// step is one answer of the model. Its blocks are messages.
type step struct {
	id   string
	n    int
	told bool // something was reported under the id
}

func (a *Adapter) step(thread string, n int) *step {
	s := a.steps[thread]
	if s == nil || s.n != n {
		s = &step{id: rand.Text(), n: n}
		a.steps[thread] = s
	}
	return s
}

func (s *step) block(index int64) string { return s.id + ":" + strconv.FormatInt(index, 10) }

func textKind(reasoning bool) string {
	if reasoning {
		return string(types.KindAssistantReason)
	}
	return string(types.KindAssistantText)
}

func (a *Adapter) output(e core.Event, v core.ModelOutput) {
	s := a.step(e.ThreadID, v.Step)
	delete(a.steps, e.ThreadID)
	for _, item := range v.Output {
		m := &corev1.Message{Id: s.block(item.Index), Kind: textKind(item.Reasoning)}
		switch call := item.Call; {
		case call != nil:
			m.Id, m.Kind = callID(e, call.ID), string(types.KindAssistantToolCall)
			m.Content = &corev1.Message_ToolCall{ToolCall: &corev1.ToolCallContent{Tool: toolName(call.Name), RawName: call.Name, Input: adaptercore.Value(call.Arguments)}}
		case item.Text == "":
			continue
		case item.Reasoning:
			m.Content = &corev1.Message_Text{Text: &corev1.TextContent{Text: item.Text}}
		default:
			m.Content = &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: item.Text, Phase: item.Phase}}
		}
		s.told = a.say(e.ThreadID, &corev1.MessageCreatedData{Message: m, ModelMessageId: &s.id, BlockIndex: &item.Index}) || s.told
	}
	if v.StopReason != "" && s.told {
		a.say(e.ThreadID, &corev1.SessionModelMessageStoppedData{ModelMessageId: s.id, StopReason: v.StopReason})
	}
}

func (a *Adapter) question(e core.Event, v core.QuestionAsked) {
	asked := &corev1.SessionQuestionAskedData{}
	if raw, err := json.Marshal(v); err != nil || adaptercore.Decode(raw, asked) != nil {
		return
	}
	a.Question(e.ThreadID, v.CallID, asked, func(answers adaptercore.Answers) {
		cmd := harness.Command{ID: "answer", Op: "answer", TurnID: e.TurnID, RequestID: v.CallID, Answers: map[string]core.Answer{}}
		for id, q := range answers {
			cmd.Answers[id] = core.Answer{OptionIDs: q.OptionIds, Text: q.Text}
		}
		a.Process.Send(cmd)
	})
}

func errorRaised(e *types.TurnError) *corev1.SessionErrorRaisedData {
	return &corev1.SessionErrorRaisedData{Type: string(e.Type), Message: e.Message, HttpStatus: adaptercore.Wide(e.HTTPStatus)}
}

// callID keeps the calls of a child apart from those of the others, whose ids a model can give again.
func callID(e core.Event, id string) string {
	if e.ThreadID == types.MainThreadID {
		return id
	}
	return e.ThreadID + ":" + e.TurnID + ":" + id
}

var toolNames = map[string]string{"Bash": "shell", "Read": "file_read", "Write": "file_write", "Edit": "file_edit", "Glob": "glob", "Grep": "grep",
	"Agent": "subagent", "Skill": "skill"}

func toolName(raw string) string {
	if rest, ours := strings.CutPrefix(raw, "mcp__"); ours && strings.Contains(rest, "__") {
		return "mcp"
	}
	return cmp.Or(toolNames[raw], "other")
}
