// SPDX-License-Identifier: Apache-2.0

package core

import (
	"errors"
	"strings"
)

const summaryPrompt = `Summarize the preceding conversation for the next model request. Preserve the user's goals and constraints, important facts, decisions, actions and results, unresolved questions, and the next steps. Identify interrupted actions with unknown results explicitly. Do not continue the task or call tools. Return only a concise factual summary.`

func (t *turn) summarize(steps []step, depth int) (string, error) {
	req := t.base
	req.Tools = nil
	req.Input = append(transcript{Steps: steps}.modelItems(req.Model), Item{Role: "user", Text: summaryPrompt})
	resp, err := t.stream(req, func(Delta) {})
	if err != nil {
		var failure *ModelError
		if len(steps) < 2 || depth >= 3 || !errors.As(err, &failure) || failure.Kind != "context_too_long" {
			return "", err
		}
		mid := len(steps) / 2
		first, err := t.summarize(steps[:mid], depth+1)
		if err != nil {
			return "", err
		}
		last, err := t.summarize(steps[mid:], depth+1)
		if err != nil {
			return "", err
		}
		return first + "\n\n" + last, nil
	}
	text := resp.text()
	if resp.Refused || strings.TrimSpace(text) == "" || len(resp.calls()) != 0 {
		return "", errors.New("model did not return a summary")
	}
	return text, nil
}
