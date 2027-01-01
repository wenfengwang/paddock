// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

var toolTimeout = 10 * time.Minute

var askDefinition = Definition{
	Name:        "AskUser",
	Description: "Ask the user one or more questions and wait for their answers. Use unique IDs for questions and their options. An empty answer means no choice was made.",
	Parameters: json.RawMessage(`{"type":"object","required":["questions"],"properties":{
    "questions":{"type":"array","minItems":1,"items":{"type":"object","required":["id","prompt"],"properties":{
      "id":{"type":"string"},"header":{"type":"string"},"prompt":{"type":"string"},
      "options":{"type":"array","items":{"type":"object","required":["id","label"],"properties":{
        "id":{"type":"string"},"label":{"type":"string"},"description":{"type":"string"}
      }}},"multiSelect":{"type":"boolean"},"freeText":{"type":"boolean"}
    }}}
  }}`),
}

var skillDefinition = Definition{
	Name:        "Skill",
	Description: "Read an enabled skill's instructions and file list by name, or a specific file by path relative to that skill.",
	Parameters:  json.RawMessage(`{"type":"object","required":["name"],"properties":{"name":{"type":"string"},"path":{"type":"string"}}}`),
}

func (s *session) configure() {
	s.base.Instructions = s.config.Instructions
	for _, d := range s.tools.Definitions(s.child) {
		if !s.readOnly || slices.Contains([]string{"Read", "Grep", "Glob"}, d.Name) {
			s.base.Tools = append(s.base.Tools, d)
		}
	}
	if !s.child {
		s.base.Tools = append(s.base.Tools, askDefinition, historyDefinition, agentDefinition,
			sendMessageDefinition, taskOutputDefinition, taskStopDefinition)
	}
	var skills []string
	for _, skill := range s.config.Skills {
		line := skill.Name
		if skill.Description != "" {
			line += ": " + skill.Description
		}
		skills = append(skills, line)
	}
	if len(skills) > 0 {
		slices.Sort(skills)
		s.base.Instructions += "\n\nAvailable skills (use Skill to load the instructions when relevant):\n- " + strings.Join(skills, "\n- ")
		s.base.Tools = append(s.base.Tools, skillDefinition)
	}
}

func (t *turn) tool(call Call) (string, error) {
	if call.Name == "Bash" && len(t.history.Pending) != 0 {
		t.steered = true
	}
	if t.steered {
		return "", errors.New("tool skipped before execution because the user sent new input; reconsider it in light of the new input, do not retry automatically")
	}
	if !slices.ContainsFunc(t.base.Tools, func(d Definition) bool { return d.Name == call.Name }) {
		return "", fmt.Errorf("tool %q is not available on this thread", call.Name)
	}
	switch call.Name {
	case "AskUser":
		return t.ask(call)
	case "Skill":
		return t.skill(call.Arguments)
	case "History":
		return t.historyTool(call.Arguments)
	case "Agent", "SendMessage":
		return t.delegate(call)
	case "TaskOutput", "TaskStop":
		return t.taskTool(call)
	case "Bash":
		return t.shell(call.Arguments)
	}
	ctx, cancel := context.WithTimeout(t.ctx, toolTimeout)
	defer cancel()
	var output string
	var err error
	t.work(func() {
		output, err = t.tools.Run(ctx, call.Name, call.Arguments)
	})
	if err != nil && t.ctx.Err() == nil && ctx.Err() != nil {
		err = fmt.Errorf("no answer within %v. The action may already have taken effect. Check the current state before retrying", toolTimeout)
	}
	return output, err
}

func toolArgs(args json.RawMessage, fields map[string]any) error {
	d := json.NewDecoder(bytes.NewReader(args))
	_, _ = d.Token() // recordStep lets only objects through
	for d.More() {
		key, _ := d.Token()
		name := key.(string)
		field, ok := fields[name]
		if !ok {
			return fmt.Errorf("unknown or repeated argument %q", name)
		}
		delete(fields, name)
		if err := d.Decode(&field); err != nil {
			return fmt.Errorf("decode %s: %w", name, err)
		}
		if field == nil {
			return fmt.Errorf("%s must not be null", name)
		}
	}
	return nil
}

func (s *session) skill(args json.RawMessage) (string, error) {
	var a struct{ Name, Path string }
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("decode Skill: %w", err)
	}
	for _, skill := range s.config.Skills {
		if skill.Name != a.Name {
			continue
		}
		if a.Path == "" {
			a.Path = "SKILL.md"
		}
		data, ok := skill.Files[a.Path]
		if !ok {
			return "", fmt.Errorf("skill %q has no file %q", a.Name, a.Path)
		}
		if a.Path == "SKILL.md" && len(skill.Files) > 1 {
			return string(data) + "\n\nSkill files:\n" + strings.Join(slices.Sorted(maps.Keys(skill.Files)), "\n"), nil
		}
		return string(data), nil
	}
	return "", fmt.Errorf("no enabled skill named %q", a.Name)
}

func (t *turn) ask(call Call) (string, error) {
	var a struct{ Questions []Question }
	if err := json.Unmarshal(call.Arguments, &a); err != nil {
		return "", fmt.Errorf("decode AskUser: %w", err)
	}
	if len(a.Questions) == 0 {
		return "", errors.New("AskUser requires at least one question")
	}
	ids := map[string]bool{}
	for i := range a.Questions {
		q := &a.Questions[i]
		if strings.TrimSpace(q.ID) == "" || ids[q.ID] || strings.TrimSpace(q.Prompt) == "" {
			return "", errors.New("each question requires a unique id and a prompt")
		}
		ids[q.ID] = true
		if len(q.Options) == 0 {
			q.FreeText = true
		}
		options := map[string]bool{}
		for _, opt := range q.Options {
			if strings.TrimSpace(opt.ID) == "" || options[opt.ID] || strings.TrimSpace(opt.Label) == "" {
				return "", errors.New("each option requires a unique id and a label")
			}
			options[opt.ID] = true
		}
	}
	t.question = call.ID
	t.publish(QuestionAsked{CallID: call.ID, Questions: a.Questions})
	for t.question != "" && t.poll(t.ctx.Done()) {
	}
	if err := t.ctx.Err(); err != nil {
		return "", err
	}
	return t.answer, nil
}
