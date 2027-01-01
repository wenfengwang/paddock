// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func (a *Adapter) requested(l line, raw []byte) {
	r := l.Request
	switch {
	case r.Subtype == "hook_callback" && r.Callback == modelSwitched:
		a.respond(l.RequestID, afterModelSwitch(r.Input))
	case r.Subtype != "can_use_tool":
		a.passThrough("control_request/"+r.Subtype, raw)
	case strings.HasPrefix(r.ToolName, "mcp__") && a.sandboxed() && r.Reason != "rule":
		a.respond(l.RequestID, map[string]any{"behavior": "allow", "updatedInput": r.Input})
	case r.ToolName != "AskUserQuestion" || !a.question(l):
		a.respond(l.RequestID, map[string]any{"behavior": "deny",
			"message": "paddock does not ask a person for permissions; the call is denied"})
	}
}

func (a *Adapter) question(l line) bool {
	var in struct {
		Questions []struct {
			Question, Header string
			Options          []struct{ Label, Description string }
			MultiSelect      bool
		}
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(l.Request.Input, &in) != nil || json.Unmarshal(l.Request.Input, &input) != nil {
		return false
	}
	thread, asked := a.threadOf(l.Request.AgentID, ""), &corev1.SessionQuestionAskedData{}
	for i, q := range in.Questions {
		question := &corev1.Question{Id: strconv.Itoa(i + 1), Header: optional(q.Header), Prompt: q.Question,
			MultiSelect: q.MultiSelect, FreeText: true}
		for _, o := range q.Options {
			question.Options = append(question.Options,
				&corev1.QuestionOption{Id: o.Label, Label: o.Label, Description: optional(o.Description)})
		}
		asked.Questions = append(asked.Questions, question)
	}
	if w := a.work[thread]; thread != types.MainThreadID && (w == nil || !w.open) {
		return false
	}
	a.say(thread, "")
	return a.Question(thread, l.RequestID, asked, func(answers map[string]*corev1.QuestionAnswer) {
		out := map[string]string{}
		for i, q := range in.Questions {
			answer := answers[strconv.Itoa(i+1)]
			parts := slices.Clone(answer.GetOptionIds())
			if text := answer.GetText(); text != "" {
				parts = append(parts, text)
			}
			if len(parts) > 0 {
				out[q.Question] = strings.Join(parts, ", ")
			}
		}
		input["answers"] = mustJSON(out)
		a.respond(l.RequestID, map[string]any{"behavior": "allow", "updatedInput": input})
	})
}

func (a *Adapter) respond(id string, response any) {
	a.Process.Send(map[string]any{"type": "control_response",
		"response": map[string]any{"subtype": "success", "request_id": id, "response": response}})
}

const (
	modelSwitched = "PostModelSwitch"
	setByPaddock  = "Paddock changed the model to apply your configuration. " +
		"If this conversation shows a /model command for it, Paddock ran that command, not the user."
)

func afterModelSwitch(input json.RawMessage) any {
	var in struct{ Source string }
	if json.Unmarshal(input, &in) != nil || in.Source != "sdk" {
		return map[string]any{}
	}
	return map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName": modelSwitched, "additionalContext": setByPaddock}}
}
