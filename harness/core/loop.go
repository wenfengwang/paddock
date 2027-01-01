// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const maxRetries = 5

var retryDelay = time.Second

func (t *turn) run() error {
	if t.manual {
		return t.compact()
	}
	for t.ctx.Err() == nil {
		if t.needsCompact() {
			if err := t.compact(); err != nil {
				return err
			}
		}
		n := len(t.history.Pending)
		req := t.base
		req.Input = t.history.modelItems(req.Model)
		resp, err := t.stream(req, t.emit)
		t.lastStop = resp.StopReason
		calls := resp.calls()
		if err == nil {
			err = t.recordStep(n, resp, calls)
		}
		if err != nil {
			if resp.StopReason != "" && t.ctx.Err() == nil {
				t.publish(ModelOutput{Step: t.trips, StopReason: resp.StopReason})
			}
			return err
		}
		output := slices.Clone(resp.Output)
		for i := range output {
			output[i].Raw = nil
		}
		t.publish(ModelOutput{Step: t.trips, Output: output, StopReason: resp.StopReason})
		if len(calls) == 0 && len(t.history.Pending) == 0 {
			t.reply = resp.text()
			return nil
		}
		t.steered = false
		for i, call := range calls {
			if err := t.ctx.Err(); err != nil {
				return err
			}
			if err := t.execute(i, call); err != nil {
				return err
			}
		}
	}
	return t.ctx.Err()
}

func (t *turn) recordStep(n int, resp Response, calls []Call) error {
	if len(resp.Output) == 0 {
		return errors.New("missing model output")
	}
	if resp.Refused && len(calls) != 0 {
		return errors.New("model refusal included a tool call")
	}
	h := t.history
	s := step{Model: t.base.Model, Inputs: h.Pending[:n:n], Output: resp.Output}
	seen := make(map[string]bool, len(calls))
	for _, call := range calls {
		args := bytes.TrimSpace(call.Arguments)
		if !json.Valid(args) || args[0] != '{' {
			return errors.New("tool arguments must be a JSON object")
		}
		if strings.TrimSpace(call.ID) == "" || strings.TrimSpace(call.Name) == "" || seen[call.ID] {
			return errors.New("invalid or duplicate tool call")
		}
		seen[call.ID] = true
		s.Results = append(s.Results, result{CallID: call.ID})
	}
	h.Pending = h.Pending[n:]
	h.Steps = append(h.Steps, s)
	u := resp.Usage
	used := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens + u.OutputTokens
	h.UsedTokens = nil
	if used > 0 {
		h.UsedTokens = &used
	}
	return t.commit(h)
}

func (r Response) calls() []Call {
	var calls []Call
	for _, item := range r.Output {
		if item.Call != nil {
			calls = append(calls, *item.Call)
		}
	}
	return calls
}

func (r Response) text() string {
	var b strings.Builder
	for _, item := range r.Output {
		if item.visibleText() {
			b.WriteString(item.Text)
		}
	}
	return b.String()
}

func (t *turn) emit(d Delta) {
	if t.ctx.Err() != nil {
		return
	}
	e := ModelDelta{Step: t.trips, Delta: d}
	if t.child {
		t.publish(e)
		return
	}
	t.post(func() { t.publish(e) })
}

func addUsage(total *Usage, u Usage) {
	total.InputTokens += u.InputTokens
	total.OutputTokens += u.OutputTokens
	total.CacheReadTokens += u.CacheReadTokens
	total.CacheWriteTokens += u.CacheWriteTokens
}

func (t *turn) callLimit() int {
	if t.child {
		return 64
	}
	return 256
}

// stream asks the model, and asks again when the request failed for the moment.
func (t *turn) stream(req Request, emit func(Delta)) (Response, error) {
	for attempt := 1; ; attempt++ {
		resp, err := t.request(req, emit)
		var failure *ModelError
		if attempt > maxRetries || !errors.As(err, &failure) || !failure.Temporary {
			return resp, err
		}
		delay := failure.RetryAfter
		if delay <= 0 || delay > time.Minute {
			delay = retryDelay << (attempt - 1)
		}
		t.publish(ModelRetrying{Step: t.trips, Attempt: attempt, Err: *failure})
		t.work(func() {
			select {
			case <-time.After(delay):
			case <-t.ctx.Done():
			}
		})
	}
}

func (t *turn) request(req Request, emit func(Delta)) (Response, error) {
	if err := t.ctx.Err(); err != nil {
		return Response{}, err
	}
	if t.trips >= t.callLimit() {
		return Response{}, fmt.Errorf("turn reached the limit of %d model calls", t.callLimit())
	}
	var resp Response
	var err error
	t.trips++
	t.work(func() {
		resp, err = t.model.Stream(t.ctx, req, emit)
	})
	addUsage(&t.usage, resp.Usage)
	if err == nil {
		err = t.ctx.Err()
	}
	return resp, err
}

func (t *turn) execute(i int, call Call) error {
	output, err := t.tool(call)
	if t.ctx.Err() != nil && err != nil {
		return t.ctx.Err()
	}
	if err != nil {
		if output != "" {
			output += "\n"
		}
		output += "Error: " + err.Error()
	}
	r := ToolResult{CallID: call.ID, Output: output, IsError: err != nil}
	if err := t.recordResult(i, r); err != nil {
		return fmt.Errorf("record %s result: %w", call.Name, err)
	}
	t.publish(ToolFinished{Name: call.Name, ToolResult: r})
	return nil
}

func (t *turn) compact() error {
	steps := t.history.Steps
	n := len(steps)
	if n > 0 && len(steps[n-1].Results) > 0 {
		n--
	}
	if n == 0 || n == 1 && steps[0].Summary != "" {
		if !t.manual {
			return nil
		}
		return errors.New("nothing to compact")
	}
	before := t.live.UsedTokens
	keepInputs := len(t.history.Pending) == 0
	t.live.Compacting = true
	t.publish(CompactionStarted{Context: t.live})
	text, err := t.summarize(steps[:n], 0)
	t.live.Compacting = false
	if err != nil {
		return err
	}
	h := t.history
	summary := step{Model: t.base.Model, Summary: text}
	if keepInputs {
		for i := len(steps) - 1; i >= 0; i-- {
			if len(steps[i].Inputs) > 0 {
				if i < n {
					summary.Inputs = steps[i].Inputs
				}
				break
			}
		}
	}
	if err := t.archivePrefix(&h, n); err != nil {
		return fmt.Errorf("archive compacted steps: %w", err)
	}
	h.Steps = append([]step{summary}, steps[n:]...)
	h.UsedTokens = nil
	if err := t.commit(h); err != nil {
		return fmt.Errorf("record summary: %w", err)
	}
	t.publish(Compacted{Manual: t.manual, Context: t.live, TokensBefore: before})
	return nil
}
