// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"errors"
	"slices"
	"time"
	"unicode/utf8"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	PartialInterval = 50 * time.Millisecond
	PartialBytes    = 4 << 10
	ProgressBytes   = 32 << 10
)

type streamKey struct {
	thread string
	key    string
}

type snapshot struct {
	streamKey
	block    modelBlock
	turn     string
	id       string
	kind     string
	progress bool
	text     string
	sentLen  int
	sentAt   time.Time
	sent     bool
	timer    clock.Timer
}

type live struct {
	streams  map[streamKey]*snapshot
	progress map[string]*snapshot
	answered map[string]string
}

func newLive() *live {
	return &live{streams: map[streamKey]*snapshot{}, progress: map[string]*snapshot{}, answered: map[string]string{}}
}

func (l *live) stop(sn *snapshot) {
	if sn.timer != nil {
		sn.timer.Stop()
		sn.timer = nil
	}
}

func (l *live) finish(sn *snapshot) {
	l.stop(sn)
	delete(l.streams, sn.streamKey)
}

func (l *live) answer(callID, thread string) {
	if sn := l.progress[callID]; sn != nil {
		l.stop(sn)
		delete(l.progress, callID)
	}
	l.answered[callID] = thread
}

func (l *live) closeStreams(thread string) []*snapshot {
	var out []*snapshot
	for _, sn := range l.streams {
		if sn.thread == thread {
			out = append(out, sn)
			l.finish(sn)
		}
	}
	slices.SortFunc(out, func(a, b *snapshot) int { return cmp.Compare(a.id, b.id) })
	return out
}

func (l *live) dropTools(thread string) {
	for k, sn := range l.progress {
		if sn.thread == thread {
			l.stop(sn)
			delete(l.progress, k)
		}
	}
	for k, t := range l.answered {
		if t == thread {
			delete(l.answered, k)
		}
	}
}

func (l *live) stopAll() {
	for _, sn := range l.streams {
		l.stop(sn)
	}
	for _, sn := range l.progress {
		l.stop(sn)
	}
	l.streams = map[streamKey]*snapshot{}
	l.progress = map[string]*snapshot{}
	l.answered = map[string]string{}
}

func (d *Daemon) textDelta(s *session, ev adapter.Event, e *corev1.MessagePartialData) {
	t := s.turns[ev.ThreadID]
	if t == nil {
		d.unconverted(s, ev, errors.New("a text delta arrived on a thread with no open turn"))
		return
	}
	key := streamKey{ev.ThreadID, e.GetMessageId()}
	sn, open := s.live.streams[key]
	if !open {
		sn = &snapshot{streamKey: key, turn: t.id, id: ids.New("msg"), kind: e.GetKind()}
	}
	if err := sn.block.observe(t, e.GetKind(), e.ModelMessageId, e.BlockIndex); err != nil {
		d.unconverted(s, ev, err)
		return
	}
	if !open {
		s.live.streams[key] = sn
	}
	sn.text += e.GetText()
	d.throttle(s, sn)
}

func (d *Daemon) toolProgress(s *session, thread string, e *corev1.MessageProgressData) {
	if _, ok := s.live.answered[e.GetCallId()]; ok {
		return
	}
	sn := s.live.progress[e.GetCallId()]
	if sn == nil {
		call, ok := s.refs[e.GetCallId()]
		if !ok {
			return
		}
		sn = &snapshot{streamKey: streamKey{thread, e.GetCallId()}, id: call.GetMessageId(), progress: true}
		if t := s.turns[thread]; t != nil {
			sn.turn = t.id
		}
		s.live.progress[e.GetCallId()] = sn
	}
	sn.text = tail(sn.text+e.GetText(), ProgressBytes)
	sn.sentLen = min(sn.sentLen, len(sn.text))
	d.throttle(s, sn)
}

func tail(text string, n int) string {
	if len(text) <= n {
		return text
	}
	text = text[len(text)-n:]
	for len(text) > 0 && !utf8.RuneStart(text[0]) {
		text = text[1:]
	}
	return text
}

func (d *Daemon) throttle(s *session, sn *snapshot) {
	now := d.now()
	since := now.Sub(sn.sentAt)
	if !sn.sent || since >= PartialInterval || len(sn.text)-sn.sentLen >= PartialBytes {
		d.sendSnapshot(s, sn)
		return
	}
	if sn.timer == nil {
		sn.timer = d.cfg.Clock.AfterFunc(PartialInterval-since, func() {
			d.post(func() {
				sn.timer = nil
				if s.deleted() || (!sn.progress && s.live.streams[sn.streamKey] != sn) || (sn.progress && s.live.progress[sn.key] != sn) {
					return
				}
				d.sendSnapshot(s, sn)
			})
		})
	}
}

func (d *Daemon) sendSnapshot(s *session, sn *snapshot) {
	s.live.stop(sn)
	sn.sent = true
	sn.sentAt = d.now()
	sn.sentLen = len(sn.text)
	at := corejson.FormatTime(sn.sentAt)
	if sn.progress {
		d.link.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Progress{Progress: &linkv1.Progress{
			SessionId: s.id, ThreadId: sn.thread, TurnId: sn.turn, OccurredAt: at,
			Data: &corev1.MessageProgressData{CallId: sn.id, Text: sn.text}}}})
		return
	}
	d.link.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Partial{Partial: &linkv1.Partial{
		SessionId: s.id, ThreadId: sn.thread, TurnId: sn.turn, OccurredAt: at,
		Data: &corev1.MessagePartialData{MessageId: sn.id, Kind: sn.kind, Text: sn.text, ModelMessageId: sn.block.id, BlockIndex: sn.block.index}}}})
}
