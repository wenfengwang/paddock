// SPDX-License-Identifier: AGPL-3.0-only

package projection_test

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection/projectiontest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view/viewtest"
)

func (h *harness) dbFold(session string) *view.Fold {
	h.t.Helper()
	f, err := projection.LoadView(h.ctx, h.db.Pool, session, math.MaxInt64, time.Now())
	if err != nil {
		h.t.Fatalf("load the view of %s: %v", session, err)
	}
	return f
}

func (h *harness) refold() {
	h.t.Helper()
	if err := pgx.BeginFunc(h.ctx, h.db.Pool, func(tx pgx.Tx) error { return projectiontest.Replay(h.ctx, tx, h.agent) }); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) newSession(s string) {
	h.t.Helper()
	h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session(s), actor("user")))
}

func renamed(events []*corev1.Event, tag string) []*corev1.Event {
	var out []*corev1.Event
	for _, e := range events {
		if e.SessionId == nil {
			continue
		}
		raw, err := corejson.Marshal(e.Data)
		if err != nil {
			panic(err)
		}
		e.Data = storetest.Data(e.Type, strings.ReplaceAll(string(raw), `"msg_`, `"msg_`+tag))
		out = append(out, e)
	}
	return out
}

func (h *harness) appendSome(events []*corev1.Event) {
	h.t.Helper()
	if err := h.tryAppend(events...); err == nil {
		return
	} else if !errors.Is(err, projection.ErrRefused) {
		h.t.Fatal(err)
	}
	for _, e := range events {
		if err := h.tryAppend(e); err != nil && !errors.Is(err, projection.ErrRefused) {
			h.t.Fatal(err)
		}
	}
}

func interleave(r *rand.Rand, logs ...[]*corev1.Event) []*corev1.Event {
	var out []*corev1.Event
	for {
		var open []int
		for i, l := range logs {
			if len(l) > 0 {
				open = append(open, i)
			}
		}
		if len(open) == 0 {
			return out
		}
		i := open[r.IntN(len(open))]
		n := min(1+r.IntN(5), len(logs[i]))
		out = append(out, logs[i][:n]...)
		logs[i] = logs[i][n:]
	}
}

func TestEquivalenceOfInterleavedSessions(t *testing.T) {
	for seed := int64(1); seed <= 60; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(uint64(seed), 7))
			h := newHarness(t)
			main := "ses_" + h.agent
			second, third := "ses_b"+h.agent, "ses_c"+h.agent
			first := viewtest.Stored(viewtest.Log(seed, 40+r.IntN(120)), h.agent, main)
			h.append(first[:2]...)
			others := interleave(r, renamed(viewtest.Stored(viewtest.Log(seed+5000, 20+r.IntN(60)), h.agent, second), "b"),
				renamed(viewtest.Stored(viewtest.Log(seed+9000, 20+r.IntN(40)), h.agent, third), "c"))
			events := interleave(r, first[2:], others)
			for len(events) > 0 {
				n := min(1+r.IntN(7), len(events))
				h.appendSome(events[:n])
				events = events[n:]
			}
			for _, s := range []string{main, second, third} {
				h.bothPaths(s)
			}
		})
	}
}

func TestModelMessageStopOnAStoredTurn(t *testing.T) {
	h := newHarness(t)
	const s, tr = "ses_model", "trn_main"
	h.append(h.ev("agent.lifecycle.created", created(1)))
	h.newSession(s)
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("main", tr)))
	msg := func(id string) *corev1.EventData {
		return &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{Message: &corev1.Message{
			Id: id, Kind: "assistant.text", Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: "same"}},
		}}}}
	}
	h.append(h.ev("message.created", msg("msg_old"), session(s), turn("main", tr)))
	old, _ := h.dbFold(s).Turn(tr)
	if old.GetModelMessageStops() == nil || len(old.GetModelMessageStops()) != 0 || len(old.GetItems()) != 1 || old.Items[0].ModelMessageId != nil {
		t.Fatalf("stored turn without model facts: %v", old)
	}
	row := func() string {
		return h.row(`SELECT seq || encode(data, 'hex') FROM gw_view_objects WHERE session_id = $1 AND kind = 'turn' AND id = $2`, s, tr)
	}
	before := row()
	stop := func(reason string) {
		h.append(h.ev("session.model_message.stopped", &corev1.EventData{Data: &corev1.EventData_SessionModelMessageStopped{
			SessionModelMessageStopped: &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1", StopReason: reason}}}, session(s), turn("main", tr)))
	}
	stop("tool_use")
	stop("tool_use")
	stop("conflict")
	if after := row(); after != before {
		t.Fatalf("a stop is written with its turn: %s, then %s", before, after)
	}
	last := msg("msg_last")
	last.GetMessageCreated().ModelMessageId = ptr("m1")
	last.GetMessageCreated().BlockIndex = ptr(int64(0))
	h.append(h.ev("message.created", last, session(s), turn("main", tr)))
	got, _ := h.dbFold(s).Turn(tr)
	if got.GetModelMessageStops()["m1"] != "tool_use" || len(got.GetItems()) != 2 || got.Items[1].GetModelMessageId() != "m1" {
		t.Fatalf("turn after the last block: %v", got)
	}
	same(t, "earlier text", got.Items[0], old.Items[0])
	h.bothPaths(s)
}

func TestARenewalTakesWhatCameMeanwhile(t *testing.T) {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", created(1), actor("user")))
	h.killScene("ses_old")
	h.outdate()
	old, err := projection.OldSessions(h.ctx, h.db.Pool)
	if err != nil || len(old) != 1 || old[0].SessionID != "ses_old" {
		t.Fatalf("the sessions to renew are %v, %v", old, err)
	}
	h.append(h.ev("agent.sandbox.recreated", empty("agent.sandbox.recreated"), actor("user")))
	h.append(h.ev("message.queued", queued(userText("msg_meanwhile", "hello")), session("ses_old"), actor("user")))
	h.outdate()
	for range 2 {
		if err := old[0].Renew(h.ctx, h.db.Pool, h.db.Store(eventstore.Options{})); err != nil {
			t.Fatal(err)
		}
		if h.queuedIDs("ses_old") != "msg_meanwhile" {
			t.Fatalf("queued %q", h.queuedIDs("ses_old"))
		}
		h.checkRebuild()
	}
}

func (h *harness) outdate() {
	h.t.Helper()
	for _, sql := range []string{`UPDATE gw_sessions SET fold = fold + 1, state = ''`, `UPDATE gw_view_objects SET kind = 'old'`} {
		if _, err := h.db.Pool.Exec(h.ctx, sql); err != nil {
			h.t.Fatal(err)
		}
	}
}
