// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// takeOver takes what the log says of the main turn when it is news to this daemon: the turn of a daemon before it, a
// turn from after the snapshot that the sandbox woke from, or an end that the gateway wrote. After such a wake that is
// also the turn that the daemon runs, because its harness is as old as the snapshot.
func (d *Daemon) takeOver(s *session) *openTurn {
	mt, change, t := s.state.GetMainTurn(), s.state.GetSandboxChange(), s.main()
	id, end := mt.GetTurnId(), mt.GetEnd()
	known, own := s.known[id], t != nil && t.id == id
	news := !known || end != nil && !s.known[end.GetEventId()] || own && rolledBack(change) && !s.known[change.GetEventId()]
	s.known[id], s.known[end.GetEventId()], s.known[change.GetEventId()] = true, true, true
	if mt == nil || !news {
		return nil
	}
	if t != nil || s.running() {
		if newer := known && !own; newer {
			return nil
		}
		d.letGo(s)
	}
	s.opener, s.last, s.work, s.stop = mt.GetOpener(), end, workOf(mt, d.now()), nil
	if st := mt.GetStop(); st != nil {
		s.stop = &stopInfo{actor: st.GetActor(), accepted: st.GetEventId()}
	}
	t = &openTurn{id: mt.GetTurnId(), origin: types.Origin(mt.GetOrigin()), startedAt: mt.GetStartedAt(),
		signed: mt.GetActed(), taken: mt.GetTaken()}
	if mt.ContinuesReason != nil {
		t.cont = &continuation{turn: mt.GetContinues(), reason: mt.GetContinuesReason()}
	}
	if end == nil {
		s.turns[types.MainThreadID] = t
	}
	return t
}

func rolledBack(c *linkv1.SandboxChange) bool {
	return c.GetReason() == "rolled_back" && !c.GetNoticed()
}

// cutBy is what cut off the turn that the log has open. reboot is the one that this daemon started after.
func (d *Daemon) cutBy(s *session, reboot *linkv1.Reboot) (reason string, cause *string) {
	switch change := s.state.GetSandboxChange(); {
	case rolledBack(change):
		return "cold_boot", &change.EventId
	case reboot != nil:
		return reboot.GetReason(), &reboot.EventId
	case d.welcomes > 1:
		return "cold_boot", nil
	case d.cfg.Start == linkv1.Start_START_UPDATE:
		return "daemon_update", nil
	}
	return "daemon_crash", nil
}

// letGo gives up what the harness does on the main thread, because the log has gone on without it. The harness is closed,
// and the messages that the log still has as queued wait again.
func (d *Daemon) letGo(s *session) {
	if s.main() != nil {
		s.closeTurn(types.MainThreadID)
	}
	s.alone()
	s.takeBack()
	if s.h != nil {
		s.h.stale = true
	}
}

// goOn ends a turn that was taken over open, and continues one that was cut off, unless a stop has been there.
func (d *Daemon) goOn(s *session, t *openTurn, reboot *linkv1.Reboot) {
	switch end := s.last; {
	case s.main() == t:
		reason, cause := d.cutBy(s, reboot)
		d.cutOff(s, reason, cause, nil)
	case s.stop == nil && end.GetOutcome() == string(types.OutcomeInterrupted) && !s.state.GetMainTurn().GetContinued():
		d.store(d.continuation(s, t, end.GetEventId(), end.GetReason(), nil)...)
	}
}

// cutOff ends the open main turn, which no harness will end any more: as stopped when a stop was accepted for it.
func (d *Daemon) cutOff(s *session, reason string, cause *string, gone []string) {
	if s.stop != nil {
		d.endTurn(s, types.MainThreadID, true, nil, s.stop.actor, &s.stop.accepted)
		return
	}
	t := s.main()
	evs := d.endEvents(s, types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: string(types.OutcomeInterrupted), Reason: proto.String(reason)}, systemActor, cause)
	d.store(append(evs, d.continuation(s, t, evs[len(evs)-1].GetId(), reason, gone)...)...)
}

// continuation queues the notice with which the agent goes on after an interrupted turn, at most once per cause.
func (d *Daemon) continuation(s *session, t *openTurn, end, reason string, gone []string) []*linkv1.Event {
	if reason == "sandbox_lost" || t.origin == types.OriginHarness || t.cont != nil && t.cont.reason == reason {
		return nil
	}
	e, h := d.noticeEvent(s, "interrupted", d.interruptedText(t, reason, gone), &end, &continuation{turn: t.id, reason: reason})
	d.hold(s, h)
	return []*linkv1.Event{e}
}
