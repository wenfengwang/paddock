// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

func wantTotals(t *testing.T, f *Fold, turns, ms int64) {
	t.Helper()
	if s := f.Summary(); s.GetTurns() != turns || s.GetTurnsDurationMs() != ms {
		t.Fatalf("summary turns %d (%d ms), want %d (%d ms)", s.GetTurns(), s.GetTurnsDurationMs(), turns, ms)
	}
}

func TestSummaryTotalsTheMainThreadsEndedTurns(t *testing.T) {
	sec := time.Second.Milliseconds()
	b := scene()
	wantTotals(t, b.fold(), 0, 0)

	b.ev("session.turn.ended", "sub_1", "trn_s", `{"outcome":"completed"}`)
	wantTotals(t, b.fold(), 0, 0)

	b.ev("session.turn.ended", "main", "trn_m", `{"outcome":"completed"}`)
	wantTotals(t, b.fold(), 1, 7*sec)
	b.ev("session.turn.ended", "main", "trn_m", `{"outcome":"failed","reason":"again"}`)
	wantTotals(t, b.fold(), 1, 7*sec)

	b.mainTurn("trn_2", "msg_u2")
	wantTotals(t, b.fold(), 1, 7*sec)
	b.ev("session.turn.ended", "main", "trn_2", `{"outcome":"interrupted","reason":"user"}`)
	wantTotals(t, b.fold(), 2, 9*sec)

	b.mainTurn("trn_3", "msg_u3")
	b.threadKilled("main", "trn_3")
	b.mainTurn("trn_4", "msg_u4")
	b.mainTurn("trn_5", "msg_u5")
	f := b.fold()
	wantTurn(t, f, "trn_4", "killed", "superseded")
	wantTotals(t, f, 2, 9*sec)

	b.ev("session.turn.ended", "main", "trn_5", `{"outcome":"stopped"}`)
	wantTotals(t, b.fold(), 3, 11*sec)
	b.ev("session.turn.ended", "main", "trn_4", `{"outcome":"completed"}`)
	wantTotals(t, b.fold(), 4, 17*sec)
}

func TestSummaryTotalsSurviveTheStoredHead(t *testing.T) {
	b := scene()
	b.ev("session.turn.ended", "main", "trn_m", `{"outcome":"completed"}`)
	b.mainTurn("trn_2", "msg_u2")
	b.ev("session.turn.ended", "main", "trn_2", `{"outcome":"interrupted","reason":"user"}`)
	b.mainTurn("trn_3", "msg_u3")
	b.ev("session.turn.ended", "main", "trn_3", `{"outcome":"completed"}`)

	f := New("ses_1")
	for _, e := range b.events {
		f.Apply(e)
		f = reload(t, f)
	}
	want := b.fold().Summary()
	if want.GetTurns() != 3 {
		t.Fatalf("the log ends %d turns", want.GetTurns())
	}
	wantTotals(t, f, want.GetTurns(), want.GetTurnsDurationMs())
}

func TestATurnEndsWithItsOwnError(t *testing.T) {
	b := scene()
	b.ev("session.error.raised", "main", "trn_m", `{"type":"harness_failed","message":"another","retrying":false}`)
	end := b.ev("session.turn.ended", "main", "trn_m", `{"outcome":"stopped","error":{"type":"rate_limited","message":"busy","httpStatus":429}}`)
	f := New("ses_1")
	for _, e := range b.events {
		f.Apply(e)
		f = reload(t, f)
	}
	if got, want := turnOf(t, f, "trn_m").GetError(), end.GetData().GetSessionTurnEnded().GetError(); got.GetHttpStatus() != 429 || !proto.Equal(got, want) {
		t.Errorf("the turn's error is %v, want %v", got, want)
	}
}
