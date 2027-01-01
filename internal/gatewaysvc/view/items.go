// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// item is what an event says as an entry of the conversation, in a turn or, without one, in its thread.
func (f *Fold) item(e *corev1.Event, t *turn) *publicv1.Item {
	it := &publicv1.Item{Id: e.GetId(), ThreadId: threadIDOf(e), At: stampOf(e), Position: f.here(), State: stateComplete, Type: &e.Type, Data: e.GetData()}
	if t != nil {
		it.ThreadId, it.TurnId = t.pb.ThreadId, &t.pb.Id
	}
	return it
}

func (f *Fold) messageItem(e *corev1.Event, t *turn, m *corev1.Message, state string, model *string, block *int64) *publicv1.Item {
	it := f.item(e, t)
	it.Id, it.Type, it.Data, it.Message, it.State, it.ModelMessageId, it.BlockIndex = m.GetId(), nil, nil, m, state, model, block
	return it
}

func (f *Fold) put(t *turn, it *publicv1.Item) {
	items := f.loose
	if t != nil {
		items = t.items
	}
	items[it.Id] = it
	f.note(Change{Kind: ChangeItem, ID: it.Id, TurnID: it.GetTurnId(), Live: it.State == stateStreaming, seq: f.at})
}

func byPosition(a, b *publicv1.Item) int { return cmp.Compare(a.Position.Value, b.Position.Value) }

func (t *turn) inOrder() []*publicv1.Item {
	return slices.SortedFunc(maps.Values(t.items), byPosition)
}

// show reads what turns show, with their items.
func (f *Fold) show(turns []*turn) {
	var ids []string
	for _, t := range turns {
		if t.items == nil {
			t.items, t.pb.Results, t.pb.ModelMessageStops = map[string]*publicv1.Item{}, []*publicv1.RunResult{}, nil
			ids = append(ids, t.pb.Id)
		}
	}
	if len(ids) > 0 && f.src != nil {
		f.read(ChangeItem, ids, 0, 0, 0)
		f.fill(f.src.Shown(ShownTypes(), ids, f.head))
	}
}

// heads reads what turns show without their items.
func (f *Fold) heads(turns []*turn) {
	var ids []string
	for _, t := range turns {
		if t.pb.Results == nil {
			t.pb.Results = []*publicv1.RunResult{}
			ids = append(ids, t.pb.Id)
		}
	}
	if len(ids) > 0 && f.src != nil {
		for _, e := range f.src.Shown(headTypes, ids, f.head) {
			f.at = e.GetSeq()
			f.event(e, f.loaded(Place(e)))
		}
	}
}

func (f *Fold) fill(events []*corev1.Event) {
	for _, e := range events {
		f.at = e.GetSeq()
		if t := f.loaded(Place(e)); t == nil || t.items != nil {
			f.event(e, t)
		}
	}
	for _, o := range f.objects {
		if t, ok := o.(*turn); ok && t.Closed > 0 {
			f.at = t.Closed
			f.closeContent(t)
		}
	}
}

func (f *Fold) event(e *corev1.Event, t *turn) {
	switch d := e.GetData().GetData().(type) {
	case *corev1.EventData_MessageCreated:
		if t != nil {
			f.message(e, t, d.MessageCreated)
		}
	case *corev1.EventData_SessionThreadStarted:
		if t == nil {
			return
		}
		it := t.items[d.SessionThreadStarted.GetSpawnedBy().GetMessageId()]
		if it == nil {
			it = f.item(e, t)
		}
		it.SpawnedThreadId = e.ThreadId
		f.put(t, it)
	case *corev1.EventData_SessionTurnStarted:
		if call := t.call(d.SessionTurnStarted.GetVia()); call != nil {
			call.ContinuedThreadId = e.ThreadId
			f.put(t, call)
		}
	case *corev1.EventData_SessionRunEnded:
		if t != nil {
			t.pb.Results = append(t.pb.Results, &publicv1.RunResult{Id: e.GetId(), At: stampOf(e), Position: f.here(), Data: d.SessionRunEnded})
			f.changes = append(f.changes, Change{Kind: ChangeTurn, ID: t.pb.Id, seq: f.at})
		}
	case *corev1.EventData_SessionModelMessageStopped:
		id := d.SessionModelMessageStopped.GetModelMessageId()
		if t == nil || t.pb.ModelMessageStops[id] != "" {
			return
		}
		if t.pb.ModelMessageStops == nil {
			t.pb.ModelMessageStops = map[string]string{}
		}
		t.pb.ModelMessageStops[id] = d.SessionModelMessageStopped.GetStopReason()
		f.changes = append(f.changes, Change{Kind: ChangeTurn, ID: t.pb.Id, seq: f.at})
	case *corev1.EventData_SessionContextCompacted:
		if t != nil {
			f.put(t, f.item(e, t))
		}
	case *corev1.EventData_SessionErrorRaised, *corev1.EventData_SessionHarnessEmitted, *corev1.EventData_SessionTaskStarted:
		f.put(t, f.item(e, t))
	default:
		if markers[e.GetType()] {
			m := markerOf(e)
			m.Position = f.here()
			for _, t := range all[*turn](f.objects, func(r Row) bool { return r.Parent == mainThreadID && r.Start <= f.at }) {
				if t.Closed == 0 || t.Closed > f.at {
					m.TurnId = &t.pb.Id
				}
			}
			f.markers[m.Id] = m
			f.note(Change{Kind: ChangeMarker, ID: m.Id, seq: f.at})
		}
	}
}

// markerOf is an event as a marker, without what only the log says of it.
func markerOf(e *corev1.Event) *publicv1.Marker {
	m := &publicv1.Marker{Id: e.GetId(), At: stampOf(e), Type: e.GetType(), Data: clone(e.GetData())}
	if c := m.Data.GetAgentCommitAccepted(); c != nil {
		c.Previous = nil
	}
	if c := m.Data.GetAgentCommitRolledBack(); c != nil {
		c.To, c.SessionId = "", ""
	}
	return m
}

func AgentMarker(e *corev1.Event) (*publicv1.Marker, bool) {
	if !AgentLevel(e.GetType()) {
		return nil, false
	}
	return markerOf(e), true
}

func (t *turn) call(ref *corev1.MessageRef) *publicv1.Item {
	if t == nil {
		return nil
	}
	return t.items[ref.GetMessageId()]
}

func (f *Fold) message(e *corev1.Event, t *turn, d *corev1.MessageCreatedData) {
	m := d.GetMessage()
	if m.GetToolResult() == nil {
		state := d.GetState()
		if m.GetToolCall() != nil {
			state = stateRunning
		}
		f.put(t, f.messageItem(e, t, m, state, d.ModelMessageId, d.BlockIndex))
		return
	}
	call := t.call(m.GetReplyTo())
	if call == nil {
		return
	}
	call.Result = &publicv1.ItemResult{Message: m, At: stampOf(e), ModelMessageId: d.ModelMessageId, BlockIndex: d.BlockIndex}
	call.State, call.Progress = "done", nil
	if m.GetToolResult().GetIsError() {
		call.State = "error"
	}
	f.put(t, call)
}

// closeContent ends what a turn left open: a call without a result, a text whose end nobody wrote down.
func (f *Fold) closeContent(t *turn) {
	for _, it := range t.inOrder() {
		switch it.State {
		case stateStreaming:
			it.At = t.pb.EndedAt
		case stateRunning:
			it.Progress = nil
		default:
			continue
		}
		it.State = stateUnfinished
		f.put(t, it)
	}
}

func (f *Fold) stream(e *corev1.Event, t *turn) {
	if d := e.GetData().GetMessageProgress(); d != nil {
		if call := t.items[d.GetCallId()]; call != nil && call.State == stateRunning {
			text := tail(d.GetText())
			call.Progress = &text
			f.note(Change{Kind: ChangeItem, ID: call.Id, TurnID: t.pb.Id, Live: true, seq: f.at})
		}
		return
	}
	d := e.GetData().GetMessagePartial()
	it := t.items[d.GetMessageId()]
	if it == nil {
		if !open(t.pb.State) {
			return
		}
		m := &corev1.Message{Id: d.GetMessageId(), Kind: d.GetKind(), Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: d.GetText()}}}
		if d.GetKind() == "assistant.reason" {
			m.Content = &corev1.Message_Text{Text: &corev1.TextContent{Text: d.GetText()}}
		}
		it = f.messageItem(e, t, m, stateStreaming, d.ModelMessageId, d.BlockIndex)
		f.liveSeq++
		it.Position = pos(encodeLivePosition(f.head, f.liveSeq))
		f.put(t, it)
		return
	}
	if it.State != stateStreaming {
		return
	}
	text := new(string)
	switch c := it.Message.GetContent().(type) {
	case *corev1.Message_AssistantText:
		text = &c.AssistantText.Text
	case *corev1.Message_Text:
		text = &c.Text.Text
	}
	old := *text
	if len(d.GetText()) < len(old) && strings.HasPrefix(old, d.GetText()) {
		return
	}
	*text, it.At = d.GetText(), stampOf(e)
	model, block := cmp.Or(it.ModelMessageId, d.ModelMessageId), cmp.Or(it.BlockIndex, d.BlockIndex)
	if model != it.ModelMessageId || block != it.BlockIndex || !strings.HasPrefix(d.GetText(), old) {
		it.ModelMessageId, it.BlockIndex = model, block
		f.put(t, it)
	} else if add := d.GetText()[len(old):]; add != "" {
		f.changes = append(f.changes, Change{Kind: ChangeDelta, ID: it.Id, TurnID: t.pb.Id, Append: add, Live: true})
	}
}

const progressLimit = 32 << 10

func tail(text string) string {
	if len(text) <= progressLimit {
		return text
	}
	cut := len(text) - progressLimit
	for cut < len(text) && !utf8.RuneStart(text[cut]) {
		cut++
	}
	return text[cut:]
}
