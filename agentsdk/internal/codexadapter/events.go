// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("code %d: %s", e.Code, e.Message) }

// note has the params of all notifications.
type note struct {
	ThreadID, TurnID, ItemID, Delta string
	SummaryIndex                    int
	Item, RequestID                 json.RawMessage
	Turn                            turn
	TokenUsage                      *struct {
		Total, Last        tokens
		ModelContextWindow int64
	}
	Error          *turnError
	WillRetry      bool
	Thread         threadInfo
	ThreadSettings *threadSettings
	Plan           []struct{ Step, Status string }
}

type turn struct {
	ID, Status string
	Error      *turnError
	DurationMs *int64
}

type turnError struct {
	Message        string
	CodexErrorInfo json.RawMessage
}

type tokens struct {
	TotalTokens, InputTokens, CachedInputTokens, CacheWriteInputTokens, OutputTokens int64
}

func (t tokens) usage() *corev1.Usage {
	return &corev1.Usage{InputTokens: t.InputTokens - t.CachedInputTokens, OutputTokens: t.OutputTokens,
		CacheReadTokens: t.CachedInputTokens, CacheWriteTokens: t.CacheWriteInputTokens}
}

type threadInfo struct {
	ID, ParentThreadID, Model, ReasoningEffort string
	Status                                     struct{ Type string }
}

func (t threadInfo) rests() bool { return t.Status.Type == "idle" || t.Status.Type == "systemError" }

func (t threadInfo) runs() bool { return t.Status.Type == "active" }

// itemInfo has the fields of all items.
type itemInfo struct {
	Type, ID, ClientID, Status, Text string
	Phase                            *string
	Summary                          []string

	Command, AggregatedOutput, ProcessID string
	ExitCode                             *int
	Changes                              []struct {
		Path, Diff string
		Kind       struct {
			Type     string
			MovePath *string `json:"move_path"`
		}
	}
	Server, Tool, Query               string
	Arguments, Result, Error, Results json.RawMessage

	Kind, AgentThreadID, AgentPath string
	Model                          *string
}

const (
	userMessage  = "userMessage"
	agentMessage = "agentMessage"
	reasoning    = "reasoning"
	command      = "commandExecution"
	subAgent     = "subAgentActivity"
	compaction   = "contextCompaction"
)

var tools = map[string]string{
	command: "shell", "fileChange": "file_patch", "mcpToolCall": "mcp", "webSearch": "web_search", subAgent: "subagent",
	"dynamicToolCall": "other", "collabAgentToolCall": "other", "functionCallOutput": "other",
	"imageView": "other", "imageGeneration": "other", "sleep": "other",
}

func idOf(raw json.RawMessage) string { return strings.Trim(string(raw), `"`) }

func (a *Adapter) handle(line []byte) {
	var m struct {
		ID, Params, Result json.RawMessage
		Method             string
		Error              *rpcError
	}
	if json.Unmarshal(line, &m) != nil {
		return
	}
	switch {
	case m.Method == "":
		r := adaptercore.Reply{Data: m.Result}
		if m.Error != nil {
			r.Err = m.Error
		}
		a.Resolve(idOf(m.ID), r)
	case m.ID == nil:
		a.notify(m.Method, m.Params, line)
	case m.Method != "item/tool/requestUserInput" || !a.question(m.ID, m.Params):
		a.Process.Send(map[string]any{"id": m.ID, "error": rpcError{-32601, "agentsdk does not handle server requests: " + m.Method}})
	}
}

func (a *Adapter) notify(method string, params json.RawMessage, line []byte) {
	if about, _, _ := strings.Cut(method, "/"); about == "thread" || about == "turn" || about == "item" {
		a.heard++
	}
	var n note
	_ = json.Unmarshal(params, &n)
	t := a.threads[n.ThreadID]
	switch method {
	case "thread/started":
		if parent := a.threads[n.Thread.ParentThreadID]; parent != nil {
			a.spawn(parent, n.Thread.ID, "", adaptercore.Optional(n.Thread.Model))
		}
	case "thread/settings/updated":
		if s := n.ThreadSettings; t == a.main && s != nil {
			a.runs(s.Model)
			a.tier, a.mode = s.ServiceTier, s.mode()
		}
	case "thread/status/changed":
	case "thread/tokenUsage/updated":
		if t != nil && n.TokenUsage != nil {
			a.count(t, n)
		}
	case "turn/started":
		if t != nil {
			a.startTurn(t, n.Turn.ID)
		}
	case "turn/completed":
		if t != nil && t.in(n.Turn.ID) {
			a.completeTurn(t, n.Turn)
		}
	case "turn/plan/updated":
		if t != nil {
			a.plan(t, n)
		}
	case "item/started", "item/completed":
		if t != nil {
			a.item(t, method == "item/completed", n.Item, line)
		}
	case "item/agentMessage/delta":
		a.partial(t, n.ItemID, agentMessage, n.Delta)
	case "item/reasoning/summaryTextDelta":
		a.partial(t, n.ItemID, reasoning, n.Delta)
	case "item/reasoning/summaryPartAdded":
		if n.SummaryIndex > 0 {
			a.partial(t, n.ItemID, reasoning, "\n\n")
		}
	case "item/commandExecution/outputDelta":
		if i := a.itemOf(t, n.ItemID, command); i != nil && !i.over && !i.task {
			a.say(t, &corev1.MessageProgressData{CallId: n.ItemID, Text: n.Delta})
		}
	case "serverRequest/resolved":
		a.DropQuestion(idOf(n.RequestID))
	case "error":
		if n.Error == nil {
			return
		}
		if t != nil && t.in(n.TurnID) && !n.WillRetry {
			t.failed = n.Error
		}
		kind, status := n.Error.class()
		a.Emit(a.owner(n.ThreadID), &corev1.SessionErrorRaisedData{Type: string(kind), Message: n.Error.Message, Retrying: n.WillRetry,
			HttpStatus: adaptercore.Wide(status)})
	case "mcpServer/startupStatus/updated":
		a.readAgain("mcpServers")
	case "skills/changed":
		a.readAgain("skills")
	default:
		a.passThrough(n.ThreadID, method, line)
	}
}

// owner is the thread that something of Codex's thread is told on.
func (a *Adapter) owner(id string) string {
	if t := a.threads[id]; t != nil && t != a.main && !t.ended {
		return t.Id
	}
	return types.MainThreadID
}

func (a *Adapter) passThrough(thread, method string, line []byte) {
	a.Emit(a.owner(thread), &corev1.SessionHarnessEmittedData{RawType: method, Raw: adaptercore.Value(line).GetStructValue()})
}

// say reports something of the thread's turn, and nothing without one.
func (a *Adapter) say(t *thread, data proto.Message) {
	if t.turn != "" {
		a.Emit(t.Id, data)
	}
}

// runs says which model the main thread has now.
func (a *Adapter) runs(model string) {
	if model != "" && model != a.model {
		a.model = model
		a.Changed(&corev1.HarnessSections{Model: &model})
	}
}

func (a *Adapter) spawn(parent *thread, id, call string, model *string) {
	t := a.threads[id]
	switch {
	case t == a.main || id == "":
		return
	case t == nil:
		t = &thread{LiveThread: &corev1.LiveThread{Id: id, Model: model}, id: id, parent: parent.Id}
		a.threads[id], a.order = t, append(a.order, t)
	case !t.ended:
		t.call = cmp.Or(t.call, call)
		return
	}
	t.Running, t.ended, t.call = true, false, call
	a.Emit(id, &corev1.SessionThreadStartedData{Kind: string(types.ThreadSubagent), ParentThreadId: &t.parent, SpawnedBy: adapter.Call(&call)})
}

func (t *thread) in(turn string) bool { return t.turn != "" && t.turn == turn }

func (t *thread) begin(turn string) {
	t.turn, t.sum, t.failed = turn, &corev1.TurnStats{Usage: &corev1.Usage{}}, nil
}

// begin starts the main thread's turn: the one that was asked for, or one of Codex's own.
func (a *Adapter) begin(turn string) {
	if a.State == adaptercore.Running {
		return
	}
	a.main.begin(turn)
	a.Begin(&corev1.SessionTurnStartedData{HarnessTurnId: &turn})
	a.Answer(nil, a.compact)
}

func (a *Adapter) startTurn(t *thread, turn string) {
	switch {
	case t == a.main:
		a.begin(turn)
	case t.turn == "" && !t.ended:
		t.begin(turn)
		t.Running = true
		a.Emit(t.Id, &corev1.SessionTurnStartedData{HarnessTurnId: &turn})
		if t.stop {
			t.stop = false
			a.Ask(t.interrupt(), func(adaptercore.Reply) {})
		}
	}
}

func (a *Adapter) completeTurn(t *thread, turn turn) {
	outcome, cause := types.OutcomeCompleted, (*types.TurnError)(nil)
	switch turn.Status {
	case "completed":
	case "interrupted":
		outcome = types.OutcomeStopped
		if t == a.main {
			cause = causeOf("Codex interrupted the turn without a stop.", turn.Error)
		}
	case "failed":
		outcome, cause = types.OutcomeFailed, causeOf("Codex reported the turn failed without an error.", turn.Error, t.failed)
	default:
		return
	}
	t.sum.DurationMs = turn.DurationMs
	if t.sum.DurationMs == nil && t.sum.Context == nil {
		t.sum = nil
	}
	a.endTurn(t, outcome, cause)
	switch {
	case t == a.main:
	case outcome == types.OutcomeCompleted:
		t.Running = false
	default:
		a.endThread(t, outcome)
	}
}

// endTurn reports the end of the turn, and as tasks the commands that go on after it.
func (a *Adapter) endTurn(t *thread, outcome types.Outcome, cause *types.TurnError) {
	left := t.open
	t.turn, t.open = "", nil
	if t == a.main {
		a.compact = ""
		if a.packing != nil {
			a.packing = proto.Bool(false)
		}
		a.End(cause, t.sum)
	} else {
		a.DropQuestions(t.Id)
		end := &corev1.SessionTurnEndedData{Outcome: string(outcome), Summary: t.sum}
		if cause != nil {
			end.Error = adapter.Failed(cause)
		}
		a.Emit(t.Id, end)
	}
	for _, i := range left {
		a.startTask(i)
	}
	maps.DeleteFunc(a.items, func(_ string, i *item) bool { return i.thread == t && !i.task })
}

// endThread ends a child, with its turn when one is open.
func (a *Adapter) endThread(t *thread, outcome types.Outcome) {
	if t.turn != "" {
		t.sum = nil
		a.endTurn(t, outcome, nil)
	}
	if !t.ended {
		t.Running, t.ended = false, true
		a.Emit(t.Id, &corev1.SessionThreadEndedData{Outcome: string(outcome)})
	}
}

func (a *Adapter) startTask(i *item) {
	if !slices.Contains(a.tasks, i) {
		a.tasks = append(a.tasks, i)
	}
	i.task, i.runs = true, true
	a.Emit(i.thread.Id, &corev1.SessionTaskStartedData{TaskId: i.id, Kind: string(types.TaskShell), Command: adaptercore.Optional(i.command)})
}

func (a *Adapter) endTask(i *item, outcome types.Outcome, exit *int) {
	if i.runs {
		i.runs = false
		a.Emit(i.thread.Id, &corev1.SessionTaskEndedData{TaskId: i.id, Outcome: string(outcome), ExitCode: adaptercore.Wide(exit)})
	}
}

func (a *Adapter) count(t *thread, n note) {
	u, last := n.TokenUsage, n.TokenUsage.Last.usage()
	t.Usage = u.Total.usage()
	if u.ModelContextWindow > 0 {
		t.window = u.ModelContextWindow
	}
	context := &corev1.ContextUsage{UsedTokens: &u.Last.TotalTokens, WindowTokens: t.window}
	if t == a.main {
		a.context = context
	}
	if t.in(n.TurnID) {
		sum := t.sum.Usage
		sum.InputTokens += last.InputTokens
		sum.OutputTokens += last.OutputTokens
		sum.CacheReadTokens += last.CacheReadTokens
		sum.CacheWriteTokens += last.CacheWriteTokens
		t.sum.Context = context
	}
}

var planStates = map[string]types.PlanStatus{"inProgress": types.PlanInProgress, "completed": types.PlanCompleted}

func (a *Adapter) plan(t *thread, n note) {
	plan := &corev1.PlanContent{}
	for _, p := range n.Plan {
		state := types.PlanPending
		if s, known := planStates[p.Status]; known {
			state = s
		}
		plan.Items = append(plan.Items, &corev1.PlanItem{Text: p.Step, Status: string(state)})
	}
	a.plans++
	a.message(t, &corev1.Message{Id: n.TurnID + "/plan/" + strconv.Itoa(a.plans), Kind: string(types.KindAssistantPlan),
		Content: &corev1.Message_Plan{Plan: plan}})
}

func (a *Adapter) message(t *thread, m *corev1.Message) {
	a.say(t, &corev1.MessageCreatedData{Message: m})
}

// itemOf is the record of an item, or nil when the id is one of another thread or kind.
func (a *Adapter) itemOf(t *thread, id, kind string) *item {
	i := a.items[id]
	if i == nil && t != nil {
		i = &item{id: id, kind: kind, thread: t}
		a.items[id] = i
	}
	if i == nil || i.thread != t || i.kind != kind {
		return nil
	}
	return i
}

func (a *Adapter) partial(t *thread, id, kind, text string) {
	if i := a.itemOf(t, id, kind); i != nil && !i.over && text != "" {
		i.told = true
		a.say(t, &corev1.MessagePartialData{MessageId: id, Kind: string(textKinds[kind]), Text: text})
	}
}

var textKinds = map[string]types.Kind{agentMessage: types.KindAssistantText, reasoning: types.KindAssistantReason}

func (a *Adapter) item(t *thread, completed bool, raw json.RawMessage, line []byte) {
	var info itemInfo
	if json.Unmarshal(raw, &info) != nil || info.ID == "" {
		a.passThrough(t.id, map[bool]string{false: "item/started", true: "item/completed"}[completed], line)
		return
	}
	i := a.itemOf(t, info.ID, info.Type)
	switch {
	case i == nil:
	case info.Type == userMessage:
		if t.turn != "" && t == a.main {
			a.Answer(nil, info.ClientID)
		}
	case !completed:
		if i.over && !i.task {
			i.over, i.told = false, false
		}
		a.itemStarted(i, info, raw)
	case !i.over:
		a.itemStarted(i, info, raw)
		i.over = true
		a.itemCompleted(i, info, raw, line)
	}
}

// itemStarted reports the call of a tool.
func (a *Adapter) itemStarted(i *item, info itemInfo, raw json.RawMessage) {
	t := i.thread
	if i.kind == compaction && t == a.main {
		a.packing = proto.Bool(true)
	}
	if i.told || tools[i.kind] == "" || i.kind == subAgent && info.Kind != "started" {
		return
	}
	i.told = true
	name, input, _, _ := tool(info, raw)
	a.message(t, &corev1.Message{Id: i.id, Kind: string(types.KindAssistantToolCall), Content: &corev1.Message_ToolCall{
		ToolCall: &corev1.ToolCallContent{Tool: name, RawName: i.kind, Input: valueOf(input)}}})
	switch {
	case i.kind == subAgent:
		a.spawn(t, info.AgentThreadID, i.id, info.Model)
	case i.kind == command && t.turn != "":
		i.command, i.process = info.Command, info.ProcessID
		t.open = append(t.open, i)
	}
}

func (a *Adapter) itemCompleted(i *item, info itemInfo, raw json.RawMessage, line []byte) {
	t := i.thread
	name, _, output, failed := tool(info, raw)
	switch {
	case i.kind == agentMessage:
		t.last = info.Text
		a.message(t, &corev1.Message{Id: i.id, Kind: string(types.KindAssistantText), Content: &corev1.Message_AssistantText{
			AssistantText: &corev1.AssistantTextContent{Text: info.Text, Phase: info.Phase}}})
	case i.kind == reasoning:
		if text := strings.Join(info.Summary, "\n\n"); text != "" || i.told {
			a.message(t, &corev1.Message{Id: i.id, Kind: string(types.KindAssistantReason),
				Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text}}})
		}
	case i.kind == compaction:
		trigger := types.CompactAuto
		if t == a.main {
			a.packing = proto.Bool(false)
			if a.compact != "" {
				trigger = types.CompactManual
			}
		}
		a.Emit(a.owner(t.id), &corev1.SessionContextCompactedData{Trigger: string(trigger)})
	case i.kind == subAgent:
		a.childTold(i, info, line)
	case name == "":
		a.passThrough(t.id, "item/completed", line)
	case i.runs && i.stopping:
		a.endTask(i, types.OutcomeStopped, info.ExitCode)
	case i.runs && failed:
		a.endTask(i, types.OutcomeFailed, info.ExitCode)
	case i.runs:
		a.endTask(i, types.OutcomeCompleted, info.ExitCode)
	default:
		t.open = slices.DeleteFunc(t.open, func(o *item) bool { return o == i })
		a.result(t, i.id+"/result", i.id, name, output, failed)
	}
}

func (a *Adapter) result(t *thread, id, call, name string, output any, failed bool) {
	a.message(t, &corev1.Message{Id: id, Kind: string(types.KindAssistantToolResult), ReplyTo: adapter.Call(&call), Content: &corev1.Message_ToolResult{
		ToolResult: &corev1.ToolResultContent{Tool: name, Output: valueOf(output), IsError: failed}}})
}

// childTold is for what a thread says of one that it has spawned. A child can take more after its run.
func (a *Adapter) childTold(i *item, info itemInfo, line []byte) {
	t := a.threads[info.AgentThreadID]
	switch known := t != nil && t != a.main; {
	case info.Kind == "started":
	case info.Kind == "interrupted" && known:
		a.endThread(t, types.OutcomeStopped)
	case info.Kind == "completed" && known:
		if t.call != "" {
			a.result(i.thread, i.id, t.call, tools[subAgent], map[string]string{"text": t.last}, false)
		}
		t.Running = t.Running && t.turn != ""
	case info.Kind != "interrupted" && info.Kind != "completed":
		a.passThrough(i.thread.id, "item/completed", line)
	}
}

type fields = map[string]any

func valueOf(v any) *structpb.Value {
	raw, _ := json.Marshal(v)
	return adaptercore.Value(raw)
}

// tool is what the log says of a call: which tool, with what, what came of it, and whether that is an error.
func tool(info itemInfo, raw json.RawMessage) (name string, input, output any, failed bool) {
	failed = info.Status == "failed" || info.Status == "declined" || info.Status == "interrupted"
	switch info.Type {
	case command:
		input, output = fields{"command": info.Command}, fields{"output": info.AggregatedOutput, "exitCode": info.ExitCode}
		failed = failed || info.ExitCode != nil && *info.ExitCode != 0
	case "fileChange":
		changes := []fields{}
		for _, c := range info.Changes {
			change := fields{"path": c.Path, "kind": c.Kind.Type, "diff": c.Diff}
			if to := c.Kind.MovePath; to != nil {
				change["movePath"] = *to
			}
			changes = append(changes, change)
		}
		slices.SortFunc(changes, func(a, b fields) int { return strings.Compare(a["path"].(string), b["path"].(string)) })
		input, output = fields{"changes": changes}, fields{"status": info.Status}
	case "mcpToolCall":
		input = fields{"server": info.Server, "tool": info.Tool, "arguments": info.Arguments}
		output = fields{"result": info.Result, "error": info.Error}
		failed = failed || info.Error != nil && string(info.Error) != "null"
	case "webSearch":
		input, output = fields{"query": info.Query}, fields{"results": info.Results}
	case subAgent:
		input = fields{"agentThreadId": info.AgentThreadID, "agentPath": info.AgentPath}
	default:
		input, output = raw, raw
	}
	return tools[info.Type], input, output, failed
}

func (a *Adapter) question(id, params json.RawMessage) bool {
	var p struct {
		ThreadID  string
		Questions []struct {
			ID, Header, Question string
			IsOther              bool
			Options              []struct{ Label, Description string }
		}
	}
	if json.Unmarshal(params, &p) != nil {
		return false
	}
	t := a.threads[p.ThreadID]
	if t == nil || t.turn == "" {
		return false
	}
	asked := &corev1.SessionQuestionAskedData{}
	for _, q := range p.Questions {
		question := &corev1.Question{Id: q.ID, Header: adaptercore.Optional(q.Header), Prompt: q.Question,
			FreeText: q.IsOther || len(q.Options) == 0}
		for _, o := range q.Options {
			question.Options = append(question.Options, &corev1.QuestionOption{Id: o.Label, Label: o.Label,
				Description: adaptercore.Optional(o.Description)})
		}
		asked.Questions = append(asked.Questions, question)
	}
	return a.Question(t.Id, idOf(id), asked, func(answers adaptercore.Answers) {
		out := fields{}
		for q, answer := range answers {
			said := append([]string{}, answer.OptionIds...)
			if text := answer.GetText(); text != "" {
				said = append(said, text)
			}
			out[q] = fields{"answers": said}
		}
		a.Process.Send(fields{"id": id, "result": fields{"answers": out}})
	})
}

func errorType(name string) types.ErrorType {
	switch name {
	case "contextWindowExceeded":
		return types.ErrorContextTooLong
	case "unauthorized":
		return types.ErrorAuthFailed
	case "usageLimitExceeded", "rateLimitExceeded", "apiKeySpendLimitExceeded", "projectSpendLimitExceeded",
		"organizationSpendLimitExceeded", "gatewaySpendLimitExceeded":
		return types.ErrorRateLimited
	case "serverOverloaded", "policyCapacityUnavailable", "internalServerError", "flexUnavailable", "sessionBudgetExceeded",
		"httpConnectionFailed", "responseStreamConnectionFailed", "responseStreamDisconnected", "responseTooManyFailedAttempts":
		return types.ErrorModelUnavailable
	}
	return types.ErrorHarnessFailed
}

// class reads codexErrorInfo: a name, or an object with one name and the HTTP status of the answer.
func (e *turnError) class() (types.ErrorType, *int) {
	var name string
	var status *int
	var object map[string]struct{ HTTPStatusCode *int }
	if json.Unmarshal(e.CodexErrorInfo, &name) != nil && json.Unmarshal(e.CodexErrorInfo, &object) == nil && len(object) == 1 {
		for name = range object {
			status = object[name].HTTPStatusCode
		}
	}
	if class := adaptercore.StatusType(status); class != types.ErrorHarnessFailed {
		return class, status
	}
	return errorType(name), status
}

// causeOf is the first of the errors that says something. When none does, the first one has the class.
func causeOf(fallback string, errs ...*turnError) *types.TurnError {
	e, message := cmp.Or(errs[0], &turnError{}), fallback
	for _, says := range errs {
		if says != nil && strings.TrimSpace(says.Message) != "" {
			e, message = says, says.Message
			break
		}
	}
	class, status := e.class()
	return &types.TurnError{Type: class, Message: message, HTTPStatus: status}
}
