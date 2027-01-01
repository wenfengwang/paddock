// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"context"
	"fmt"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type question struct {
	thread string
	reply  func(Answers)
}

type Answers = map[string]*corev1.QuestionAnswer

// Question reports what the harness asks the user in the request id, and has reply give it the answers. It says
// whether somebody can answer that, which on the main thread needs a turn. The caller holds the lock.
func (h *Harness) Question(thread, id string, asked *corev1.SessionQuestionAskedData, reply func(Answers)) bool {
	_, open := h.questions[id]
	if open || id == "" || thread == types.MainThreadID && h.State != Running || !answerable(asked.Questions) {
		return false
	}
	h.questions[id] = question{thread, reply}
	h.Report(adapter.Event{ThreadID: thread, Data: asked, Request: id})
	return true
}

func (h *Harness) AnswerQuestion(_ context.Context, id string, answers Answers) error {
	h.Lock()
	defer h.Unlock()
	q, open := h.questions[id]
	if !open {
		return fmt.Errorf("no pending question %q", id)
	}
	delete(h.questions, id)
	q.reply(answers)
	return nil
}

// DropQuestion is for a request that the harness has taken back.
func (h *Harness) DropQuestion(id string) { delete(h.questions, id) }

// DropQuestions is for a thread whose turn has ended.
func (h *Harness) DropQuestions(thread string) {
	for id, q := range h.questions {
		if q.thread == thread {
			delete(h.questions, id)
		}
	}
}

func answerable(qs []*corev1.Question) bool {
	ids := map[string]bool{"": true}
	for _, q := range qs {
		options := map[string]bool{"": true}
		for _, o := range q.Options {
			if options[o.Id] {
				return false
			}
			options[o.Id] = true
		}
		if ids[q.Id] || q.Prompt == "" || len(q.Options) == 0 && !q.FreeText {
			return false
		}
		ids[q.Id] = true
	}
	return len(qs) > 0
}
