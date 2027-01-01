// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"cmp"
	"encoding/base64"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// input is a message that Claude Code was given.
type input struct {
	added bool // goes along with a later one, and gets no answer of its own
	ran   bool // the turn does not wait for it any more
}

type mainTurn struct {
	compact bool
	sum     *corev1.TurnStats // of the runs that have ended
	used    *corev1.Usage
	window  int64
	model   string
	runErr  *types.TurnError
	failure *types.TurnError
	refused *types.TurnError
}

const (
	maxImage = 3_932_160
	maxPDF   = 20 << 20
)

var nativeAttachments = func() []types.NativeAttachment {
	var out []types.NativeAttachment
	for _, t := range types.ImageMediaTypes {
		out = append(out, types.NativeAttachment{MediaType: t, MaxSize: maxImage, Inline: true})
	}
	return append(out, types.NativeAttachment{MediaType: "application/pdf", MaxSize: maxPDF, Inline: true})
}()

func (a *Adapter) StartTurn(msgs []adapter.Message) error {
	return a.Start(msgs, func() {
		a.notices, a.main = nil, mainTurn{}
		a.write(msgs)
	})
}

func (a *Adapter) Compact(msg adapter.Message) error {
	return a.Start([]adapter.Message{msg}, func() {
		a.notices, a.main = nil, mainTurn{compact: true}
		a.send(msg.Id, "/compact", false)
	})
}

func (a *Adapter) Deliver(msg adapter.Message) error {
	return a.Give(msg, func() { a.write([]adapter.Message{msg}) })
}

var commandRe = regexp.MustCompile(`^/[^/\s]+(\s|$)`)

// write has Claude Code answer all the messages at once, with the last of them that is no command.
func (a *Adapter) write(msgs []adapter.Message) {
	command := func(m adapter.Message) bool { return len(m.Files) == 0 && commandRe.MatchString(adaptercore.Text(m)) }
	for i, m := range msgs {
		asksLater := slices.ContainsFunc(msgs[i+1:], func(m adapter.Message) bool { return !command(m) })
		a.send(m.Id, content(m), asksLater && !command(m))
	}
}

func (a *Adapter) send(id string, content any, added bool) {
	a.inputs[id] = &input{added: added}
	l := map[string]any{"type": "user", "uuid": id, "session_id": "", "parent_tool_use_id": nil,
		"message": map[string]any{"role": "user", "content": content}}
	if added {
		l["shouldQuery"] = false
	}
	a.Process.Send(l)
}

func content(m adapter.Message) any {
	if len(m.Files) == 0 {
		return adaptercore.Text(m)
	}
	blocks := []any{map[string]any{"type": "text", "text": adaptercore.Text(m)}}
	for _, f := range m.Files {
		kind := "image"
		if f.MediaType == "application/pdf" {
			kind = "document"
		}
		blocks = append(blocks, map[string]any{"type": kind, "source": map[string]any{
			"type": "base64", "media_type": f.MediaType, "data": base64.StdEncoding.EncodeToString(f.Data)}})
	}
	return blocks
}

func (a *Adapter) lifecycle(l line) {
	in := a.inputs[l.CommandUUID]
	if in == nil {
		return
	}
	switch l.State {
	case "started":
		a.Answer(nil, l.CommandUUID)
	case "completed":
		a.Answer(nil, l.CommandUUID)
		in.ran = true
	case "cancelled", "discarded", "refused":
		a.Answer(&types.RefusedError{Reason: "Claude Code " + l.State + " the message"}, l.CommandUUID)
		in.ran = true
	}
	a.maybeEnd()
}

// begin reports the start of the turn in which Claude Code works.
func (a *Adapter) begin() {
	if a.State == adaptercore.Idle {
		if !a.busy {
			return
		}
		a.main = mainTurn{}
	}
	a.Begin(&corev1.SessionTurnStartedData{Triggers: a.notices})
	a.notices = nil
}

func (a *Adapter) waiting() bool {
	for _, in := range a.inputs {
		if !in.ran {
			return true
		}
	}
	return false
}

func (a *Adapter) maybeEnd() {
	if a.State == adaptercore.Running && !a.busy && !a.waiting() {
		a.finish()
	}
}

func (a *Adapter) finish() {
	t := a.main
	a.main = mainTurn{}
	clear(a.inputs)
	delete(a.answers, types.MainThreadID)
	a.endWork(func(keeper string) bool { return keeper == types.MainThreadID })
	if a.lastContext != nil && t.window > 0 {
		t.sum.Context = &corev1.ContextUsage{UsedTokens: a.lastContext, WindowTokens: t.window}
	}
	if proto.Size(t.sum) == 0 {
		t.sum = nil
	} else if t.sum.Usage == nil {
		t.sum.Usage = &corev1.Usage{}
	}
	a.End(cmp.Or(t.failure, t.refused), t.sum)
}

func (a *Adapter) result(l line) {
	a.fast = cmp.Or(l.FastState, a.fast)
	used := l.Usage.sum(nil)
	a.mainUsage = l.Usage.sum(a.mainUsage)
	failed := l.IsError || l.Subtype != "" && l.Subtype != "success"
	if a.busy && (failed || l.Result != "" || len(l.Errors) > 0 || proto.Size(used) > 0) {
		a.begin()
	}
	a.busy = false
	delete(a.answers, types.MainThreadID)
	ids := slices.DeleteFunc(append(l.UserMessageUUIDs, l.UserMessageUUID), func(id string) bool { return id == "" })
	onlyAdded := !failed && l.NumTurns != nil && *l.NumTurns == 0 && len(ids) > 0
	for _, id := range ids {
		a.Answer(nil, id)
		in := a.inputs[id]
		onlyAdded = onlyAdded && in != nil && in.added
		if in != nil {
			in.ran = true
		}
	}
	if onlyAdded {
		a.maybeEnd()
		return
	}
	if a.State != adaptercore.Running {
		return
	}
	t := &a.main
	if t.sum == nil {
		t.sum = &corev1.TurnStats{}
	}
	run := &corev1.SessionRunEndedData{
		Subtype: l.Subtype, IsError: &l.IsError, DurationMs: l.DurationMs, Text: optional(l.Result)}
	if l.Usage != nil {
		t.used = l.Usage.sum(t.used)
		run.Usage, t.sum.Usage = used, t.used
	}
	if l.TotalCostUSD != nil {
		cost := *l.TotalCostUSD - a.costSeen
		if cost < 0 {
			cost = *l.TotalCostUSD
		}
		a.costSeen, run.CostUsd = *l.TotalCostUSD, &cost
	}
	add(&t.sum.CostUsd, run.CostUsd)
	add(&t.sum.RoundTrips, l.NumTurns)
	add(&t.sum.DurationMs, l.DurationMs)
	t.sum.StopReason = cmp.Or(l.StopReason, t.sum.StopReason)
	if m := l.ModelUsage[t.model]; m.ContextWindow > 0 {
		t.window = m.ContextWindow
	} else {
		for _, m := range l.ModelUsage {
			t.window = max(t.window, m.ContextWindow)
		}
	}
	t.failure = nil
	if failed {
		t.failure = cmp.Or(t.runErr, &types.TurnError{Type: types.ErrorHarnessFailed, Message: failureText(l)})
	}
	t.runErr = nil
	a.Say(run)
	if a.Stopping() || !a.waiting() {
		a.finish()
	}
}

func add[T int64 | float64](sum **T, v *T) {
	if v == nil {
		return
	}
	n := *v
	if *sum != nil {
		n += **sum
	}
	*sum = &n
}

// sum is before with u.
func (u *usage) sum(before *corev1.Usage) *corev1.Usage {
	if u == nil {
		return before
	}
	return &corev1.Usage{InputTokens: before.GetInputTokens() + u.Input, OutputTokens: before.GetOutputTokens() + u.Output,
		CacheReadTokens: before.GetCacheReadTokens() + u.CacheRead, CacheWriteTokens: before.GetCacheWriteTokens() + u.CacheWrite}
}

func failureText(l line) string {
	reasons := slices.DeleteFunc(l.Errors, func(s string) bool { return strings.TrimSpace(s) == "" })
	if len(reasons) > 0 {
		return strings.Join(reasons, "; ")
	}
	if strings.TrimSpace(l.Result) != "" {
		return l.Result
	}
	return "Claude Code reported the run failed without a reason."
}
