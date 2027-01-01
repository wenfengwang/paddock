// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var agentDefinition = Definition{
	Name:        "Agent",
	Description: "Delegate a self-contained task to a general-purpose subagent. It shares the workspace, not your conversation. The result includes a thread_id for SendMessage.",
	Parameters: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["prompt"],"properties":{
    "prompt":{"type":"string","description":"The task, context and expected result."},
    "description":{"type":"string","description":"A short label for the task."},
    "model":{"type":"string","description":"A model available on this endpoint. Defaults to your model."},
    "effort":{"type":"string","description":"An effort the selected model offers. Inherits your effort only when using your model."},
    "read_only":{"type":"boolean","description":"Restrict tools to Read, Grep, Glob and enabled skills."},
    "run_in_background":{"type":"boolean","description":"Return immediately and receive the result automatically when ready. By default, wait for the result."}
  }}`),
}

var sendMessageDefinition = Definition{
	Name:        "SendMessage",
	Description: "Continue an idle subagent in its own context, with the same model, tools and foreground or background mode.",
	Parameters: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["thread_id","message"],"properties":{
    "thread_id":{"type":"string","description":"The thread_id returned by Agent."},
    "message":{"type":"string","description":"Follow-up instructions for the subagent."}
  }}`),
}

func (t *turn) newChild(call Call) (*childRecord, error) {
	spec := Thread{Model: t.base.Model, SpawnedBy: call.ID, StartedAt: time.Now()}
	var effort *string
	if err := toolArgs(call.Arguments, map[string]any{
		"prompt": &spec.Prompt, "description": &spec.Description, "model": &spec.Model,
		"effort": &effort, "run_in_background": &spec.Background, "read_only": &spec.ReadOnly,
	}); err != nil {
		return nil, fmt.Errorf("Agent: %w", err)
	}
	if strings.TrimSpace(spec.Prompt) == "" {
		return nil, errors.New("Agent requires a prompt")
	}
	if effort != nil {
		if *effort == "" {
			return nil, errors.New("Agent effort must not be empty")
		}
		spec.Effort = *effort
	} else if spec.Model == t.base.Model {
		spec.Effort = t.base.Effort
	}
	if _, ok := t.config.Models[spec.Model]; !ok && (len(t.config.Models) > 0 || spec.Model != t.base.Model) {
		return nil, fmt.Errorf("Agent: model %q is not available", spec.Model)
	}
	if err := CheckModel(t.config.Models, spec.Model, spec.Effort); err != nil {
		return nil, fmt.Errorf("Agent: %w", err)
	}
	spec.ID = "child_" + rand.Text()
	return &childRecord{Thread: spec}, nil
}

func (t *turn) idleChild(args json.RawMessage) (child *childRecord, message string, err error) {
	var id string
	if err := toolArgs(args, map[string]any{"thread_id": &id, "message": &message}); err != nil {
		return nil, "", fmt.Errorf("SendMessage: %w", err)
	}
	if strings.TrimSpace(message) == "" {
		return nil, "", errors.New("SendMessage requires a message")
	}
	for _, child := range t.history.Work.Children {
		if child.ID == id && child.State == "idle" {
			return child, message, nil
		}
	}
	return nil, "", fmt.Errorf("no idle subagent with thread_id %q", id)
}

func (s *session) threads() []Thread {
	threads := make([]Thread, 0, len(s.history.Work.Children))
	for _, c := range s.history.Work.Children {
		threads = append(threads, c.Thread)
	}
	return threads
}

func (t *turn) delegate(call Call) (string, error) {
	var child *childRecord
	var prompt, via string
	var err error
	first := call.Name == "Agent"
	if first {
		child, err = t.newChild(call)
	} else {
		child, prompt, err = t.idleChild(call.Arguments)
		via = call.ID
	}
	if err != nil {
		return "", err
	}
	parent := t.ctx
	if child.Background {
		if t.foreground {
			return "", errors.New("cannot start background work from a background notification")
		}
		if err := t.backgroundLimit(); err != nil {
			return "", err
		}
		parent = t.session.ctx
	}
	child.State, child.TurnID = "running", rand.Text()
	if first {
		prompt = child.Prompt
		t.history.Work.Children = remember(t.history.Work.Children, child, func(c *childRecord) string { return c.State })
	}
	if err := t.checkpoint(); err != nil {
		return "", err
	}
	if child.tools == nil {
		child.tools = t.tools.NewThread()
	}
	ctx, cancel := context.WithCancel(parent)
	r, spec := &run{cancel: cancel}, child.Thread
	var reply string
	var end TurnEnded
	t.follow(spec.ID, r, func() {
		defer cancel()
		reply, end = t.runChild(ctx, spec, child.tools, prompt, first)
		if ctx.Err() != nil {
			end.Outcome, end.Err = "stopped", nil
		}
	}, func() { t.childEnded(child, reply, end) })
	t.session.publish(Event{ThreadID: spec.ID, TurnID: spec.TurnID, Data: TurnStarted{
		Child: &spec, Via: via, Context: modelContext(t.config.Models[spec.Model]),
	}})
	if spec.Background {
		return fmt.Sprintf(`{"thread_id":%q,"state":"running"}`, spec.ID), nil
	}
	t.wait(r.done)
	if err := t.ctx.Err(); err != nil {
		return "", err
	}
	if end.Outcome == "stopped" {
		end.Err = errors.New("subagent stopped")
	}
	data, _ := json.Marshal(map[string]string{"thread_id": spec.ID, "result": reply})
	return string(data), end.Err
}

func (s *session) runChild(ctx context.Context, spec Thread, tools Tools, prompt string, first bool) (string, TurnEnded) {
	child := &session{
		ctx: ctx, config: s.config, model: s.model, store: s.store, tools: tools,
		history: transcript{ID: spec.ID}, child: true, readOnly: spec.ReadOnly,
		forward: func(e Event) { s.post(func() { s.publish(e) }) },
	}
	if !first {
		h, err := resume(ctx, s.store, spec.ID)
		if err != nil {
			return "", TurnEnded{Outcome: "failed", Err: fmt.Errorf("resume child %s: %w", spec.ID, err)}
		}
		child.history = h
	}
	child.setModel(spec.Model, spec.Effort)
	child.configure()
	child.base.Instructions += "\n\nYou are a subagent sharing the workspace with your parent. Return your findings in your final reply."
	if child.readOnly {
		child.base.Instructions += " This task is read-only."
	}
	if err := child.accept([]Message{{ID: spec.TurnID, Role: "user", Text: prompt}}); err != nil {
		return "", TurnEnded{Outcome: "failed", Err: fmt.Errorf("record child prompt: %w", err)}
	}
	t := &turn{session: child, ctx: ctx, id: spec.TurnID, threadID: spec.ID, foreground: true}
	end := t.executeTurn()
	return t.reply, end
}

func (s *session) childEnded(child *childRecord, reply string, end TurnEnded) {
	turnID, usage := child.TurnID, end.Usage
	if child.Usage != nil {
		addUsage(&usage, *child.Usage)
	}
	child.State, child.TurnID, child.Usage = "idle", "", &usage
	if end.Outcome != "completed" {
		now := time.Now()
		child.State, child.EndedAt, child.tools = end.Outcome, &now, nil
	}
	if child.Background {
		if end.Err != nil {
			reply = end.Err.Error()
		}
		end.Pending = s.notify(Trigger{Kind: "thread", ID: child.ID, Outcome: end.Outcome}, reply)
	}
	finished := child.Thread
	end.Child = &finished
	if s.checkpoint() == nil {
		s.publish(Event{ThreadID: child.ID, TurnID: turnID, Data: end})
	}
}
