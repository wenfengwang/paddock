// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (e *env) goesDown() {
	e.settle()
	e.gw.SetDown(true)
	e.gw.Wait(func() bool { return !e.gw.Connected() })
}

func (e *env) mainEnds(sid string) int {
	n := 0
	for _, l := range e.gw.SessionLog(sid) {
		if strings.HasPrefix(l, "session.turn.ended main ") {
			n++
		}
	}
	return n
}

// cuts are the ways in which a turn is cut off, with what the agent reads of them.
var cuts = []struct {
	name       string
	away, back func(e *env)
	by         string
}{
	{"planned restart", func(e *env) {
		e.d.Restart()
		if err := e.exited(0); !errors.Is(err, ErrRestart) {
			e.t.Fatalf("Run returned %v", err)
		}
	}, func(e *env) { e.boot(linkv1.Start_START_RESTART) }, "a daemon restart. The restart succeeded."},
	{"crash", (*env).stop, func(e *env) { e.boot(linkv1.Start_START_CRASH) }, "a daemon crash. The daemon is running again."},
	{"update", (*env).stop, func(e *env) { e.boot(linkv1.Start_START_UPDATE) }, "a daemon update. The update succeeded."},
	{"cold boot", (*env).stop, func(e *env) { e.boot(linkv1.Start_START_REBOOT) }, "a cold boot of the sandbox. The sandbox is running again."},
	{"reboot", (*env).stop, func(e *env) { e.gw.Reboot("daemon_hung"); e.boot(linkv1.Start_START_REBOOT) },
		"a sandbox reboot after the daemon stopped responding. The sandbox is running again."},
	{"hung for good", (*env).goesDown, func(e *env) { e.gw.SandboxFailed(); e.comesBack() },
		"a sandbox reboot after the daemon stopped responding. The sandbox is running again."},
	{"older snapshot", (*env).goesDown, func(e *env) { e.gw.SandboxChange("rolled_back"); e.comesBack() },
		"a cold boot of the sandbox. The sandbox is running again."},
}

// TestAStopOutlivesTheDaemon: a stop ends the turn for good, whether it was accepted before the daemon went away, came
// while it was away, or came when the daemon was about to go on with the turn.
func TestAStopOutlivesTheDaemon(t *testing.T) {
	for _, cut := range cuts {
		for _, when := range []string{"before", "meanwhile", "after"} {
			for _, asking := range []bool{false, true} {
				name := cut.name + "/" + when
				if asking {
					name += "/with a question open"
				}
				t.Run(name, func(t *testing.T) {
					e := newEnv(t, fakeadapter.AllCaps)
					a, _ := e.running("ses_1")
					if asking {
						ask(e, a, "main", "req-1")
					}
					var stop string
					if when == "before" {
						stop = e.gw.UserStop("ses_1")
						e.gw.WaitLog("ses_1", "message.accepted main "+stop)
					}
					cut.away(e)
					gate := make(chan struct{})
					switch when {
					case "meanwhile":
						stop = e.gw.UserStop("ses_1")
					case "after":
						<-e.op.Started
						e.op.SetGate(gate)
					}
					cut.back(e)
					if when == "after" {
						<-e.op.Started
						stop = e.gw.UserStop("ses_1")
					}
					e.gw.WaitLog("ses_1", "message.accepted main "+stop)
					e.settle()

					end := findEvent(e, "session.turn.ended", "main")
					causes := []string{acceptedOf(e, stop).GetId(), acceptedOf(e, stop).GetCause()}
					stopped := end.GetData().GetSessionTurnEnded().GetOutcome() == "stopped" && end.GetActor().GetKind() == "user" && slices.Contains(causes, end.GetCause())
					if want := when == "before" || when == "meanwhile" && cut.name != "planned restart"; stopped != want {
						t.Errorf("the turn's end %v, want stopped by the user %v", end, want)
					}
					if n, q := e.mainEnds("ses_1"), e.gw.Queued("ses_1"); n != 1 || len(q) != 0 {
						t.Errorf("%d ends and %v queued, want one end and nothing", n, q)
					}
					var next *fakeadapter.Adapter
					if when == "after" {
						e.op.SetGate(nil)
						close(gate)
						next = e.op.Next(t)
						e.noCall(next)
					} else if len(e.op.Opened()) != 1 {
						t.Errorf("%d harnesses opened after the stop", len(e.op.Opened())-1)
					}
					e.gw.Wait(a.Closed)
					_, read := e.nextTurn("ses_1", next)
					if want := map[bool]int{true: 1}[cut.name == "older snapshot"]; len(read) != want {
						t.Errorf("before its next message the agent reads %v", read)
					}
				})
			}
		}
	}
}

func elsewhere(typ, sid string, turn, cause *string, data *corev1.EventData) *linkv1.Event {
	e := &linkv1.Event{Id: ids.New("evt"), Type: typ, SessionId: &sid, TurnId: turn, Actor: &corev1.Actor{Kind: "agent"}, Cause: cause, OccurredAt: "2026-12-03T14:05:00.000Z", Data: data}
	if cause != nil {
		e.Actor = &corev1.Actor{Kind: "user", Id: proto.String("usr_1")}
	}
	if turn != nil {
		e.ThreadId = proto.String("main")
	}
	return e
}

func startData(origin string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: &origin}}}
}

func endData(outcome string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: outcome}}}
}

// TestADaemonOfAnOlderSnapshotLetsGoOfItsTurn: a daemon that wakes from an older snapshot still runs the turn it ran
// then. It closes the harness, writes nothing for that turn, and the session goes on where the log is.
func TestADaemonOfAnOlderSnapshotLetsGoOfItsTurn(t *testing.T) {
	caps := fakeadapter.AllCaps
	caps.DeliverIntoRunningTurn = false
	for _, tc := range []struct {
		name string
		then func(e *env, held string) // what the log has from after the snapshot
		cut  bool                      // a turn is open in the log
	}{
		{"the turn is still open", func(*env, string) {}, true},
		{"it had ended", func(e *env, held string) {
			e.gw.WriteElsewhere(elsewhere("session.turn.ended", "ses_1", proto.String(e.gw.MainTurn("ses_1").GetTurnId()), nil, endData("completed")),
				elsewhere("message.cancelled", "ses_1", nil, nil, &corev1.EventData{Data: &corev1.EventData_MessageCancelled{MessageCancelled: &corev1.MessageCancelledData{MessageId: held, Reason: "stopped"}}}))
		}, false},
		{"another is open", func(e *env, held string) {
			q, id := e.gw.QueuedEvent("ses_1", held), ids.New("trn")
			e.gw.WriteElsewhere(elsewhere("session.turn.ended", "ses_1", proto.String(e.gw.MainTurn("ses_1").GetTurnId()), nil, endData("completed")),
				elsewhere("session.turn.started", "ses_1", &id, &q, startData("user")),
				elsewhere("message.accepted", "ses_1", &id, &q, &corev1.EventData{Data: &corev1.EventData_MessageAccepted{MessageAccepted: &corev1.MessageAcceptedData{MessageId: held}}}))
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, caps)
			a, _ := e.running("ses_1")
			ask(e, a, "main", "req-1")
			held := e.gw.UserText("ses_1", "and then?")
			e.waitKnown("ses_1", held)
			e.goesDown()
			tc.then(e, held)
			change := e.gw.SandboxChange("rolled_back")
			before := len(e.gw.Log())
			e.comesBack()
			e.gw.Wait(a.Closed)
			e.settle()
			open := e.gw.MainTurn("ses_1")
			if a.Stops() != 0 {
				t.Errorf("the harness was asked %d times to stop", a.Stops())
			}
			if !tc.cut {
				if added := e.gw.Log()[before:]; len(added) != 0 {
					t.Errorf("the daemon wrote %v", added)
				}
				_, read := e.nextTurn("ses_1", nil)
				e.hears("ses_1", read, change, "rolled_back")
				return
			}
			b := e.op.Next(t)
			c := b.NextCall(t)
			end := findEvent(e, "session.turn.ended", "main")
			if d := end.GetData().GetSessionTurnEnded(); end.GetTurnId() != open.GetTurnId() || d.GetOutcome() != "interrupted" || d.GetReason() != "cold_boot" || end.GetCause() != change {
				t.Errorf("the end %v of %v, want it cut off by %s", end, open, change)
			}
			ns := notices(e, "ses_1")
			if len(ns) != 2 || ns[0].GetCause() != end.GetId() || ns[1].GetCause() != change {
				t.Fatalf("notices %v", ns)
			}
			want := []string{ns[0].GetData().GetMessageQueued().GetMessage().GetId(), ns[1].GetData().GetMessageQueued().GetMessage().GetId()}
			if slices.Contains(e.gw.Queued("ses_1"), held) {
				want = append(want, held+"-2")
			}
			if !slices.Equal(c.IDs(), want) {
				t.Errorf("the agent goes on with %v, want %v", c.IDs(), want)
			}
			c.Return(nil)
			b.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
			e.gw.WaitLog("ses_1", "session.turn.ended main completed")
			if q := e.gw.Queued("ses_1"); len(q) != 0 {
				t.Errorf("%v stays queued", q)
			}
		})
	}
}

// TestTheGatewaysEndStands: the gateway ends the open turns when it gives up on a hung daemon. When that daemon answers
// again after all, the turn has the end that the log has, and only that one.
func TestTheGatewaysEndStands(t *testing.T) {
	t.Run("the turn still runs", func(t *testing.T) {
		e := newEnv(t, fakeadapter.AllCaps)
		a, _ := e.running("ses_1")
		e.goesDown()
		failed := e.gw.SandboxFailed()
		e.comesBack()
		e.op.Next(t).NextCall(t)
		end := findEvent(e, "session.turn.ended", "main")
		if n := e.mainEnds("ses_1"); n != 1 || end.GetCause() != failed || !a.Closed() || a.Stops() != 0 {
			t.Fatalf("%d ends, the last %v; the harness closed %v, stopped %d times", n, end, a.Closed(), a.Stops())
		}
		ns := notices(e, "ses_1")
		if len(ns) != 1 || ns[0].GetCause() != end.GetId() {
			t.Fatalf("notices %v", ns)
		}
		wantWords(t, noticeOf(ns[0]), "a sandbox reboot after the daemon stopped responding")
	})
	t.Run("the daemon has gone on", func(t *testing.T) {
		caps := fakeadapter.AllCaps
		caps.DeliverIntoRunningTurn = false
		e := newEnv(t, caps)
		a, _ := e.running("ses_1")
		held := e.gw.UserText("ses_1", "and then?")
		e.waitKnown("ses_1", held)
		e.goesDown()
		a.Emit(turnEnded(types.OutcomeCompleted))
		a.NextCall(t).Return(nil)
		a.Emit(turnStarted(types.OriginUser))
		e.gw.SandboxFailed()
		e.gw.ExpectViolation("after its end")
		e.comesBack()
		e.gw.WaitLog("ses_1", "message.accepted main "+held)
		a.Emit(textMessage("main", "done"), turnEnded(types.OutcomeCompleted))
		e.gw.WaitLog("ses_1", "session.turn.ended main completed")
		e.settle()
		if n := len(notices(e, "ses_1")); n != 0 || a.Closed() {
			t.Fatalf("%d notices, the harness closed %v", n, a.Closed())
		}
	})
}

// TestAStopWaitsForNobody: a harness that does not take a stop holds up neither another session nor the daemon, and a
// late stop does not hit the session's next turn.
func TestAStopWaitsForNobody(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	gate := make(chan struct{})
	a.SetStopGate(gate)
	stop := e.gw.UserStop("ses_1")
	e.gw.WaitLog("ses_1", "message.accepted main "+stop)

	b, c, m := e.open("ses_2")
	c.Return(nil)
	b.Emit(threadStarted("hs_2"), turnStarted(types.OriginUser), textMessage("main", "hi"))
	e.gw.WaitLog("ses_2", "message.accepted main "+m)
	other := e.gw.UserStop("ses_2")
	e.gw.WaitLog("ses_2", "message.accepted main "+other)
	e.gw.Wait(func() bool { return b.Stops() == 1 })
	b.Emit(turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_2", "session.turn.ended main stopped")
	if r := e.gw.Request(linkv1.Query_QUERY_WORK, t0.Add(minute), waitReply); r.GetResult() == nil {
		t.Fatalf("the daemon answers %v", r)
	}
	beats := e.gw.Heartbeats()
	e.clk.Advance(HeartbeatInterval)
	e.gw.Wait(func() bool { return e.gw.Heartbeats() > beats })

	a.Emit(turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	next := e.gw.UserText("ses_1", "go on")
	e.waitKnown("ses_1", next)
	e.noCall(a)
	close(gate)
	if c := a.NextCall(t); a.Stops() != 1 || !slices.Equal(c.IDs(), []string{next}) {
		t.Fatalf("after %d stops the harness gets %v", a.Stops(), c.IDs())
	}
}
