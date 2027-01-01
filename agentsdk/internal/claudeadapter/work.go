// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"
)

// work is a child thread, with what Claude Code says of it beside its start, or a task of the thread owner.
type work struct {
	thread *corev1.SessionThreadStartedData
	facts  *corev1.LiveThread
	task   *corev1.SessionTaskStartedData
	owner  string
	run    string
	open   bool
	ended  bool
	orphan bool
	err    *types.TurnError
	told   end
}

type end struct {
	outcome types.Outcome
	reason  string
	exit    *int64
	output  *corev1.TaskOutput
}

var threadKinds = map[string]types.ThreadKind{
	"local_agent":         types.ThreadSubagent,
	"remote_agent":        types.ThreadSubagent,
	"in_process_teammate": types.ThreadSubagent,
	"local_workflow":      types.ThreadWorkflow,
}

// outcomes are those of a task's status and of the state of a workflow's agent.
var outcomes = map[string]types.Outcome{
	"completed": types.OutcomeCompleted, "done": types.OutcomeCompleted,
	"failed": types.OutcomeFailed, "error": types.OutcomeFailed,
	"killed": types.OutcomeStopped, "stopped": types.OutcomeStopped,
}

func (a *Adapter) recordOf(id string) *work {
	if a.work[id] == nil {
		a.work[id] = &work{}
		a.order = append(a.order, id)
	}
	return a.work[id]
}

func (a *Adapter) startThread(id string, started *corev1.SessionThreadStartedData) *work {
	w := a.recordOf(id)
	w.thread, w.facts, w.ended, w.told = started, &corev1.LiveThread{Id: id, Running: true}, false, end{}
	a.Emit(id, proto.CloneOf(started))
	return w
}

func (a *Adapter) openTurn(w *work, run, via string) {
	if w.open {
		return
	}
	w.open, w.run, w.facts.Running = true, run, true
	a.Emit(w.facts.Id, &corev1.SessionTurnStartedData{Via: adapter.Call(&via)})
}

func (a *Adapter) startTask(w *work) {
	w.open = true
	a.Emit(w.owner, w.task)
}

func (a *Adapter) callOf(id string) *call {
	if a.calls[id] == nil {
		a.calls[id] = &call{thread: types.MainThreadID, answered: true}
	}
	return a.calls[id]
}

func (a *Adapter) spawned(callID, thread string) {
	if callID != "" {
		a.callOf(callID).child = thread
	}
}

func (a *Adapter) workStarted(l line) {
	w := a.work[l.TaskID]
	if l.TaskID == "" || l.Ambient && w != nil {
		return
	}
	if w != nil && w.thread != nil && w.told.outcome != "" && (l.RunID == "" || l.RunID != w.run) {
		a.end(w, w.told)
	}
	switch {
	case l.Ambient:
		a.recordOf(l.TaskID).ended = true
	case w == nil || w.thread != nil && w.ended:
		a.newWork(l)
	case w.thread != nil:
		w.thread.Background = cmp.Or(l.IsBackgrounded, w.thread.Background)
		a.spawned(l.ToolUseID, l.TaskID)
		a.openTurn(w, l.RunID, l.ToolUseID)
	default:
		w.run = l.RunID
	}
}

func (a *Adapter) newWork(l line) {
	parent := a.owner(l.ToolUseID)
	if p := a.work[l.ParentTaskID]; p != nil && p.thread != nil {
		parent = l.ParentTaskID
	}
	kind, child := threadKinds[l.TaskType]
	if w := a.work[l.TaskID]; w != nil {
		parent, kind, child = *w.thread.ParentThreadId, types.ThreadKind(w.thread.Kind), true
	}
	if child {
		a.spawned(l.ToolUseID, l.TaskID)
		w := a.startThread(l.TaskID, &corev1.SessionThreadStartedData{Kind: string(kind), ParentThreadId: &parent,
			SpawnedBy: adapter.Call(&l.ToolUseID), AgentType: optional(cmp.Or(l.SubagentType, l.WorkflowName)),
			Description: optional(l.Description), Prompt: optional(l.Prompt), Background: l.IsBackgrounded})
		w.orphan = l.ParentTaskID != "" && parent != l.ParentTaskID
		a.openTurn(w, l.RunID, "")
		return
	}
	t := &corev1.SessionTaskStartedData{
		TaskId: l.TaskID, Kind: string(types.TaskOther), Description: optional(l.Description)}
	c := a.calls[l.ToolUseID]
	switch {
	case l.TaskType == "monitor_mcp" || l.TaskType == "monitor_ws" || c != nil && c.name == "Monitor":
		t.Kind = string(types.TaskMonitor)
	case l.TaskType == "local_bash":
		t.Kind = string(types.TaskShell)
	}
	if c != nil {
		var in struct {
			Command string `json:"command"`
		}
		decode(c.input, &in)
		t.Command = optional(in.Command)
	}
	w := a.recordOf(l.TaskID)
	w.task, w.owner, w.run = t, parent, l.RunID
	if l.TaskType != "local_bash" || l.IsBackgrounded == nil || *l.IsBackgrounded {
		a.startTask(w)
	}
}

func (a *Adapter) workChanged(l line, raw []byte) {
	w := a.work[l.TaskID]
	notified := l.Subtype == "task_notification"
	if w != nil && w.thread == nil && w.task == nil {
		return
	}
	if w == nil || w.ended || w.run != "" && l.RunID != "" && l.RunID != w.run {
		if notified && !a.notified[l.UUID] {
			a.notified[l.UUID] = l.UUID != ""
			a.passThrough("system/task_notification", raw)
		}
		return
	}
	background := l.Patch.IsBackgrounded
	switch {
	case w.thread != nil:
		if l.Usage != nil && l.Usage.Total != nil {
			w.facts.TotalTokens = l.Usage.Total
		}
		w.thread.Background = cmp.Or(background, w.thread.Background)
		a.workflowAgents(w.facts, l.WorkflowProgress)
	case !w.open && background != nil && *background:
		a.startTask(w)
	}
	outcome, over := outcomes[cmp.Or(l.Patch.Status, l.Status)]
	if !over {
		return
	}
	w.told.outcome = cmp.Or(w.told.outcome, outcome)
	w.told.reason = cmp.Or(strings.TrimSpace(l.Summary), l.Patch.Error, w.told.reason)
	if !notified {
		return
	}
	if a.State == adaptercore.Idle && (w.thread != nil || w.open) {
		kind := types.TriggerTask
		if w.thread != nil {
			kind = types.TriggerThread
		}
		a.notices = slices.DeleteFunc(a.notices, func(t *corev1.Trigger) bool { return t.Id == l.TaskID })
		a.notices = append(a.notices, &corev1.Trigger{Kind: string(kind), Id: l.TaskID, Outcome: string(outcome)})
	}
	if w.task != nil {
		w.told.output = readOutput(l.OutputFile)
		if w.task.Kind == string(types.TaskShell) {
			w.told.exit = exitCode(l.Summary)
		}
	} else if w.thread.Kind == string(types.ThreadWorkflow) {
		w.facts.Result = cmp.Or(workflowResult(l.OutputFile), w.facts.Result)
	}
	a.end(w, w.told)
}

const childFailedQuietly = "Claude Code reported the subagent's run failed without a reason."

func (a *Adapter) end(w *work, e end) {
	if w.ended {
		return
	}
	w.told = end{}
	if t := w.task; t != nil {
		if w.open {
			a.Emit(w.owner, &corev1.SessionTaskEndedData{
				TaskId: t.TaskId, Outcome: string(e.outcome), ExitCode: e.exit, Output: e.output})
		}
		w.open, w.ended = false, true
		return
	}
	t := w.facts.Id
	for _, id := range a.order {
		c := a.work[id]
		if c.thread != nil && c.thread.Kind == string(types.ThreadWorkflowAgent) && *c.thread.ParentThreadId == t {
			a.end(c, end{outcome: types.OutcomeStopped})
		}
	}
	if tl := a.tails[t]; tl != nil {
		a.readTail(tl)
		delete(a.tails, t)
	}
	delete(a.answers, t)
	a.DropQuestions(t)
	if w.open {
		ended := &corev1.SessionTurnEndedData{Outcome: string(e.outcome)}
		if e.outcome == types.OutcomeFailed {
			reason := cmp.Or(e.reason, childFailedQuietly)
			ended.Error = adapter.Failed(cmp.Or(w.err, &types.TurnError{Type: types.ErrorHarnessFailed, Message: reason}))
		}
		a.Emit(t, ended)
	}
	w.open, w.err, w.facts.Running = false, nil, false
	if e.outcome != types.OutcomeStopped && w.thread.Kind == string(types.ThreadSubagent) {
		return
	}
	w.ended = true
	a.Emit(t, &corev1.SessionThreadEndedData{Outcome: string(e.outcome)})
	maps.DeleteFunc(a.calls, func(_ string, c *call) bool {
		over := c.child == t
		if over {
			c.child = ""
		}
		return c.thread == t || over && c.answered
	})
}

func (a *Adapter) workflowAgents(workflow *corev1.LiveThread, progress []agentProgress) {
	phases := &corev1.WorkflowPhaseList{}
	for _, p := range progress {
		switch {
		case p.Type == "workflow_phase":
			phases.Values = append(phases.Values, &corev1.WorkflowPhase{Index: p.Index, Title: p.Title})
		case p.Type == "workflow_agent" && p.AgentID != "":
			a.workflowAgent(workflow.Id, p)
		}
	}
	if len(phases.Values) > 0 {
		workflow.Phases = phases
	}
}

func (a *Adapter) workflowAgent(workflow string, p agentProgress) {
	w := a.work[p.AgentID]
	if w == nil {
		w = a.startThread(p.AgentID, &corev1.SessionThreadStartedData{Kind: string(types.ThreadWorkflowAgent),
			ParentThreadId: &workflow, AgentType: optional(p.AgentType), Description: optional(p.Label),
			Prompt: optional(p.PromptPreview)})
		a.openTurn(w, "", "")
		a.tails[p.AgentID] = &tail{thread: p.AgentID}
	}
	if w.ended || w.thread == nil {
		return
	}
	t := w.facts
	t.Phase, t.TotalTokens = cmp.Or(p.PhaseIndex, t.Phase), cmp.Or(p.Tokens, t.TotalTokens)
	t.Model, t.Error = cmp.Or(optional(p.Model), t.Model), cmp.Or(optional(p.Error), t.Error)
	t.Result = cmp.Or(optional(p.ResultPreview), t.Result)
	outcome, over := outcomes[p.State]
	if p.Skipped && outcome == types.OutcomeFailed {
		outcome = types.OutcomeStopped
	}
	if over {
		a.end(w, end{outcome: outcome, reason: p.Error})
	}
}

func (a *Adapter) listChanged(l line) {
	a.listed = map[string]bool{}
	for _, t := range l.Tasks {
		a.listed[t.TaskID] = true
	}
	a.endWork(func(keeper string) bool { return keeper != types.MainThreadID && keeper != "" && !a.listed[keeper] })
}

func (a *Adapter) endWork(over func(keeper string) bool) {
	for _, id := range a.order {
		if w := a.work[id]; w.open && over(a.keeper(w)) {
			a.end(w, cmp.Or(w.told, end{outcome: types.OutcomeStopped}))
		}
	}
}

func (a *Adapter) keeper(w *work) string {
	for w.thread != nil {
		switch parent := *w.thread.ParentThreadId; {
		case a.listed[w.facts.Id] || w.thread.GetBackground():
			return w.facts.Id
		case w.orphan:
			return ""
		case parent == types.MainThreadID:
			return parent
		default:
			w = a.work[parent]
		}
	}
	return w.task.TaskId
}

var exitCodeRe = regexp.MustCompile(
	`(?s)^Background command ".*" (?:completed \(exit code (-?\d+)\)|failed with exit code (-?\d+))$`)

func exitCode(summary string) *int64 {
	if m := exitCodeRe.FindStringSubmatch(summary); m != nil {
		if n, err := strconv.ParseInt(m[1]+m[2], 10, 64); err == nil {
			return &n
		}
	}
	return nil
}

const (
	outputTail        = 8192
	workflowFileMax   = 1 << 20
	workflowResultMax = 32 << 10
)

func lastBytes(path string, limit int64) (data []byte, size int64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, -1
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, -1
	}
	data, err = io.ReadAll(io.NewSectionReader(f, max(info.Size()-limit, 0), limit))
	if err != nil {
		return nil, -1
	}
	return data, info.Size()
}

func readOutput(path string) *corev1.TaskOutput {
	data, size := lastBytes(path, outputTail)
	if size < 0 {
		return nil
	}
	cut := size > outputTail
	for cut && len(data) > 0 && !utf8.RuneStart(data[0]) {
		data = data[1:]
	}
	return &corev1.TaskOutput{Text: strings.ToValidUTF8(string(data), "\uFFFD"), TotalBytes: size, Truncated: cut}
}

func workflowResult(path string) *string {
	data, size := lastBytes(path, workflowFileMax)
	var out struct {
		Result json.RawMessage `json:"result"`
	}
	if size > workflowFileMax || json.Unmarshal(data, &out) != nil ||
		len(out.Result) == 0 || string(out.Result) == "null" {
		return nil
	}
	var buf bytes.Buffer
	if json.Compact(&buf, out.Result) != nil || buf.Len() > workflowResultMax {
		return nil
	}
	return ptr(buf.String())
}

const outputWait = 2 * time.Second

// Work asks for what each shell command and monitor has written so far. The rest Claude Code tells by itself.
func (a *Adapter) Work(ctx context.Context) (*corev1.LiveWork, error) {
	a.Lock()
	out := &corev1.LiveWork{Threads: []*corev1.LiveThread{a.MainThread(a.model, cmp.Or(a.mainUsage, &corev1.Usage{}))}}
	ctx, cancel := context.WithTimeout(ctx, outputWait)
	defer cancel()
	var wg sync.WaitGroup
	for _, id := range a.order {
		w := a.work[id]
		if w.thread != nil {
			out.Threads = append(out.Threads, proto.CloneOf(w.facts))
		}
		if w.task == nil || !w.open {
			continue
		}
		t := &corev1.LiveTask{Id: id}
		out.Tasks = append(out.Tasks, t)
		if w.task.Kind == string(types.TaskOther) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var says struct {
				Output     string
				TotalBytes int64 `json:"total_bytes"`
				Truncated  bool
			}
			if a.ask(ctx, "get_task_output", map[string]any{"task_id": id}, &says) == nil {
				t.Output = &corev1.TaskOutput{Text: says.Output, TotalBytes: says.TotalBytes, Truncated: says.Truncated}
			}
		}()
	}
	a.Unlock()
	wg.Wait()
	return out, nil
}
