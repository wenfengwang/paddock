// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const listed = 10

func (h *Host) Settle(ctx context.Context, commit string, reruns []*linkv1.InboxRunRef) []string {
	ctx, cancel := clock.WithTimeout(ctx, h.o.Clock, settleLimit)
	defer cancel()
	v := h.since(ctx, commit)
	select {
	case <-v.settled:
	case <-ctx.Done():
	}
	var names []string
	byName := map[string][]*linkv1.InboxRunRef{}
	for _, ref := range reruns {
		if byName[ref.GetName()] == nil {
			names = append(names, ref.GetName())
		}
		byName[ref.GetName()] = append(byName[ref.GetName()], ref)
	}
	lines := h.connectionLines(v)
	for _, name := range names {
		lines = append(lines, "inbox "+name+": "+h.rerunLine(ctx, byName[name]))
	}
	return lines
}

func (h *Host) connectionLines(v *version) (lines []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, name := range slices.Sorted(maps.Keys(v.connections)) {
		c, why := v.connections[name], ""
		switch {
		case c == nil && v.entries[name] == nil:
			why = "still disconnecting from its platform"
		case c == nil:
			why = "still connecting. How it went will be in ~/.paddock/status/inbox/" + name + ".json"
		case c.GetError() == "":
			continue
		case c.GetClose():
			why = "closed, but it may still be registered with its platform: " + c.GetError()
		default:
			why = "not connected: " + c.GetError()
		}
		lines = append(lines, "inbox "+name+": "+why)
	}
	return lines
}

func (h *Host) rerunLine(ctx context.Context, refs []*linkv1.InboxRunRef) string {
	lines, _ := h.outcomes(ctx, refs)
	return "re-ran " + count(len(refs), "failed event") + ". " + strings.Join(lines, "; ")
}

func (h *Host) Outcomes(ctx context.Context, refs []*linkv1.InboxRunRef) []string {
	ctx, cancel := clock.WithTimeout(ctx, h.o.Clock, settleLimit)
	defer cancel()
	lines, open := h.outcomes(ctx, refs)
	if open > 0 {
		lines = append(lines, "What has not finished goes on. How it went will be in ~/.paddock/status/inbox/"+refs[0].GetName()+"/")
	}
	return lines
}

func (h *Host) outcomes(ctx context.Context, refs []*linkv1.InboxRunRef) (lines []string, open int) {
	var failed []string
	var ok, messages int
	for _, ref := range refs {
		e := h.wait(ctx, ref)
		line := fmt.Sprintf("%06d %s", ref.GetNumber(), e.String())
		lines = append(lines, line)
		switch {
		case e == nil:
			open++
		case e.failure != nil:
			failed = append(failed, line)
		default:
			ok++
			messages += e.messages
		}
	}
	if len(refs) <= listed {
		return lines, open
	}
	lines = []string{fmt.Sprintf("%d ok, %s sent", ok, messageCount(messages))}
	if len(failed) > 0 {
		lines = append(lines, fmt.Sprintf("%d failed, the first: %s", len(failed), failed[0]))
	}
	if open > 0 {
		lines = append(lines, fmt.Sprintf("%d not finished yet", open))
	}
	return lines, open
}

// wait answers the run of ref when it has ended, and nil when ctx ends first.
func (h *Host) wait(ctx context.Context, ref *linkv1.InboxRunRef) *run {
	h.mu.Lock()
	r := h.run(ref)
	if r.ref == nil {
		h.forget(ref, r)
	}
	h.mu.Unlock()
	select {
	case <-r.done:
		return r
	case <-ctx.Done():
		if h.mu.Lock(); !r.over {
			r = nil
		}
		h.mu.Unlock()
		return r
	}
}

func (r *run) String() string {
	switch {
	case r == nil:
		return "has not finished yet"
	case r.failure != nil:
		return "failed: " + r.failure.line()
	}
	return "ok, " + messageCount(r.messages) + " sent"
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func messageCount(n int) string {
	if n == 0 {
		return "no message"
	}
	return count(n, "message")
}
