// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"slices"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func createdEvent(t *testing.T) *corev1.Event {
	t.Helper()
	at := corejson.FormatTime(time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC))
	js := `{"id":"evt_0001","seq":1,"type":"session.lifecycle.created","agentId":"agt_1","sessionId":"ses_1","threadId":null,"turnId":null,` +
		`"actor":{"kind":"agent","id":null,"name":null},"cause":null,"occurredAt":"` + at + `","recordedAt":"` + at + `",` +
		`"data":{"harness":"claude-code","config":{},"metadata":{}}}`
	e := &corev1.Event{}
	if err := corejson.Unmarshal([]byte(js), e); err != nil {
		t.Fatal(err)
	}
	return e
}

func createdFold(t *testing.T) *view.Fold {
	t.Helper()
	f := view.New("ses_1")
	f.Apply(createdEvent(t))
	return f
}

type watchStore struct{ itemReads int }

func (s *watchStore) Row(view.ChangeKind, string) (view.Row, bool) { return view.Row{}, false }
func (s *watchStore) Rows(kind view.ChangeKind, _ []string, _, _ int64, _ int) []view.Row {
	if kind == view.ChangeItem {
		s.itemReads++
	}
	return nil
}
func (s *watchStore) Shown([]string, []string, int64) []*corev1.Event {
	s.itemReads++
	return nil
}
func (s *watchStore) Between(_, _ int64, _ bool, _ int) []*corev1.Event { return nil }
func (s *watchStore) Err() error                                        { return nil }

func TestWatchTurnFrameSkipsTurnItems(t *testing.T) {
	store := &watchStore{}
	f := view.Open("ses_1", store)
	start := createdEvent(t)
	f.Apply(start)
	thread, turn := "main", "trn_1"
	changes := f.Apply(&corev1.Event{Id: "evt_0002", Seq: 2, Type: "session.turn.started", AgentId: start.AgentId,
		SessionId: start.SessionId, ThreadId: &thread, TurnId: &turn, OccurredAt: start.OccurredAt, RecordedAt: start.RecordedAt,
		Data: &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{}}}})
	w := &sessionWatch{id: "ses_1", given: map[string]uint64{}}
	if err := w.apply(f, 2, changes, true); err != nil {
		t.Fatal(err)
	}
	for _, frame := range w.pending {
		if turn, ok := frame.(*publicv1.SessionWatchFrameTurn); ok && turn.GetTurn().GetId() == "trn_1" {
			if store.itemReads != 0 {
				t.Fatalf("turn frame loaded items %d times", store.itemReads)
			}
			return
		}
	}
	t.Fatal("missing turn frame")
}

func TestWatchOrdersItemsAroundTurnHeads(t *testing.T) {
	f := createdFold(t)
	session, main, id := "ses_1", "main", "trn_1"
	f.Apply(&corev1.Event{Type: "session.turn.started", SessionId: &session, ThreadId: &main, TurnId: &id,
		Data: &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{}}}})
	thread := view.Change{Kind: view.ChangeThread, ID: main}
	turn := view.Change{Kind: view.ChangeTurn, ID: id}
	item := view.Change{Kind: view.ChangeItem, ID: "msg_1", TurnID: id}
	delta := view.Change{Kind: view.ChangeDelta, ID: "msg_1", TurnID: id, Append: "!", Live: true}
	if got := inOrder(f, session, []view.Change{item, delta, turn, thread}); !slices.Equal(got, []view.Change{thread, turn, item, delta}) {
		t.Fatalf("open turn: %v", got)
	}
	f.Apply(&corev1.Event{Type: "session.turn.ended", SessionId: &session, ThreadId: &main, TurnId: &id,
		Data: &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "completed"}}}})
	if got := inOrder(f, session, []view.Change{turn, item, thread}); !slices.Equal(got, []view.Change{thread, item, turn}) {
		t.Fatalf("ended turn: %v", got)
	}
}
