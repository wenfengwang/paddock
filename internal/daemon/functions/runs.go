// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/link"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	useLimit    = 30 * time.Second
	settleLimit = 30 * time.Second
	keepEndings = 10 * time.Minute
)

type runKey struct {
	name        string
	number, run int64
}

func keyOf(ref *linkv1.InboxRunRef) runKey {
	return runKey{ref.GetName(), ref.GetNumber(), ref.GetRun()}
}

// run is one run of an event: one that was only asked for so far, one that is going, or one that ended lately.
type run struct {
	ref      *linkv1.InboxRunRef
	done     chan struct{}
	over     bool
	failure  *failure
	messages int
}

// run answers the run of ref. h.mu is held.
func (h *Host) run(ref *linkv1.InboxRunRef) *run {
	key := keyOf(ref)
	r := h.runs[key]
	if r == nil {
		r = &run{done: make(chan struct{})}
		h.runs[key] = r
	}
	return r
}

// forget drops a run that ended, or that never came, after a while. h.mu is held.
func (h *Host) forget(ref *linkv1.InboxRunRef, r *run) {
	h.o.Clock.AfterFunc(keepEndings, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if key := keyOf(ref); h.runs[key] == r && (r.ref == nil || r.over) {
			delete(h.runs, key)
		}
	})
}

func (h *Host) Run(ev *linkv1.InboxEvent) {
	h.mu.Lock()
	r := h.run(ev.GetRef())
	known, written := r.ref != nil, h.written
	r.ref = ev.GetRef()
	h.mu.Unlock()
	if !known {
		over := h.begin()
		h.spawn(func() {
			defer over()
			<-written
			h.handle(r, ev, over)
		})
	}
}

func (h *Host) Runs() []*linkv1.InboxRunRef {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*linkv1.InboxRunRef
	for _, r := range h.runs {
		if r.ref != nil && !r.over {
			out = append(out, r.ref)
		}
	}
	slices.SortFunc(out, func(a, b *linkv1.InboxRunRef) int {
		return cmp.Or(strings.Compare(a.GetName(), b.GetName()), cmp.Compare(a.GetNumber(), b.GetNumber()), cmp.Compare(a.GetRun(), b.GetRun()))
	})
	return out
}

func (h *Host) handle(r *run, ev *linkv1.InboxEvent, late func()) {
	v, m, fail := h.placed(ev)
	if h.ctx.Err() != nil {
		return
	}
	ref, started := ev.GetRef(), h.o.Clock.Now()
	fin := &linkv1.FinishInboxRunRequest{Ref: ref, Commit: ev.GetCommit(), StartedAt: corejson.FormatTime(started)}
	if v != nil {
		fin.Commit = v.commit
	}
	rec, run, in := h.records.begin(ev, fin.Commit, fin.StartedAt)
	if fail == nil && in == nil {
		fail = &failure{text: "the request of this event is gone: " + recordPath(ref) + " cannot be read"}
	}
	output := ""
	if fail == nil {
		output, fail = h.invoke(v, m, in, fin)
	}
	if h.ctx.Err() != nil {
		return
	}
	fin.DurationMs = h.o.Clock.Now().Sub(started).Milliseconds()
	if fail != nil {
		fail.text = h.mask(fail.text)
		fin.Error = &linkv1.InboxError{Message: fail.text, File: fail.file, Line: fail.place.line, Column: fail.column}
	}
	h.records.end(rec, run, fin, output, fail)
	sent, fail := h.finish(fin, fail, late)
	if h.ctx.Err() != nil {
		return
	}
	h.records.answered(rec, run, sent, fail)
	h.mu.Lock()
	defer h.mu.Unlock()
	r.over, r.failure, r.messages = true, fail, len(fin.GetMessages())
	close(r.done)
	h.forget(ref, r)
}

func (h *Host) placed(ev *linkv1.InboxEvent) (*version, *module, *failure) {
	ctx, cancel := clock.WithTimeout(h.ctx, h.o.Clock, useLimit)
	defer cancel()
	v, name := h.since(ctx, ev.GetCommit()), ev.GetRef().GetName()
	if v == nil {
		return nil, nil, &failure{text: fmt.Sprintf("the version %s was not in place in this sandbox after %s, so %s did not run",
			short(ev.GetCommit()), seconds(useLimit), name)}
	}
	e := v.entries[name]
	if e == nil {
		return v, nil, &failure{text: fmt.Sprintf("the version %s has no inbox entry %s", short(v.commit), name)}
	}
	m := h.built(v, e)
	if m.err != "" {
		return v, m, positioned(m.err)
	}
	return v, m, nil
}

func (h *Host) invoke(v *version, m *module, in *input, fin *linkv1.FinishInboxRunRequest) (string, *failure) {
	limits, limit := h.limits(), h.duration()
	t := &task{Op: "run", Name: m.name, Code: m.Path, Request: in.request, Tick: in.tick, Source: provenance(fin.GetRef()),
		Messages: limits.GetMessages(), MessageBytes: limits.GetMessageBytes(), ResponseBytes: limits.GetResponseBytes()}
	if s := h.source(m.name); s != nil {
		t.State = s.State
	}
	o, err := h.execute(h.ctx, h.environ(v.def), t, limit)
	if err != nil {
		return "", &failure{text: err.Error()}
	}
	output := m.clean(o.output)
	if fail := m.failure("run", o, limit); fail != nil {
		return output, fail
	}
	fin.Response, fin.Messages = o.Response, o.Messages
	return output, nil
}

func (h *Host) finish(fin *linkv1.FinishInboxRunRequest, fail *failure, late func()) ([]*linkv1.InboxDelivery, *failure) {
	var res *linkv1.FinishInboxRunResponse
	err := link.Call(h.ctx, h.o.Clock, func(ctx context.Context) (err error) {
		if res, err = h.o.Gateway.FinishInboxRun(ctx, fin); err != nil {
			late()
		}
		return err
	})
	ref := fin.GetRef()
	switch {
	case err != nil:
		h.log.Error("inbox: a run's result was refused", "entry", ref.GetName(), "event", ref.GetNumber(), "run", ref.GetRun(), "err", err)
		return nil, &failure{text: "Paddock did not take the result of this run: " + err.Error()}
	case res.GetStale():
		return nil, &failure{text: "nothing of this run was used, because a later run took the event over"}
	case res.GetError() != "":
		return nil, &failure{text: res.GetError()}
	}
	return res.GetDeliveries(), fail
}

var position = regexp.MustCompile(`^([^\s:]+):(\d+):(\d+) `)

func positioned(text string) *failure {
	at := position.FindStringSubmatch(text)
	if at == nil {
		return &failure{text: text}
	}
	line, _ := strconv.ParseInt(at[2], 10, 64)
	column, _ := strconv.ParseInt(at[3], 10, 64)
	where := place{file: at[1], line: line, column: column}
	return &failure{place: where, text: text[len(at[0]):] + "\n    at " + where.String()}
}

func provenance(ref *linkv1.InboxRunRef) string {
	return fmt.Sprintf("[inbox %s, event %06d: %s]", ref.GetName(), ref.GetNumber(), recordPath(ref))
}

func recordPath(ref *linkv1.InboxRunRef) string {
	return fmt.Sprintf("~/.paddock/status/inbox/%s/%06d.json", ref.GetName(), ref.GetNumber())
}

func short(commit string) string { return commit[:min(7, len(commit))] }

// State writes down what the gateway says, beside the caller and in the order in which it came. With nil it only removes
// what no entry of the live version has.
func (h *Host) State(st *linkv1.InboxState) {
	h.mu.Lock()
	listed, before, written := h.live.names(), h.written, make(chan struct{})
	h.written = written
	h.mu.Unlock()
	h.spawn(func() {
		defer close(written)
		<-before
		h.records.state(st, listed)
	})
}
