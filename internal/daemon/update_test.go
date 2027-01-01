// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// releases is a fake Config.Install: each download waits for its result
// on gate, and each commit returns the next error on commits.
type releases struct {
	mu        sync.Mutex
	downloads []string
	committed []string
	gate      chan error
	commits   chan error
}

func newReleases(e *env) *releases {
	r := &releases{gate: make(chan error), commits: make(chan error, 4)}
	e.install = func(ctx context.Context, rel *linkv1.DaemonRelease) (func() error, error) {
		r.mu.Lock()
		r.downloads = append(r.downloads, rel.GetVersion())
		r.mu.Unlock()
		select {
		case err := <-r.gate:
			if err != nil {
				return nil, err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return func() error {
			r.mu.Lock()
			r.committed = append(r.committed, rel.GetVersion())
			r.mu.Unlock()
			select {
			case err := <-r.commits:
				return err
			default:
				return nil
			}
		}, nil
	}
	return r
}

func (r *releases) counts() (downloads, commits int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.downloads), len(r.committed)
}

// fetch names a release in the next Welcome and waits until the daemon has it.
func (r *releases) fetch(e *env, version string) {
	e.t.Helper()
	e.gw.SetDaemonRelease(version)
	e.reconnect()
	e.gw.Wait(func() bool { return e.gw.Fetched() == version })
}

// stays has the gateway say that the daemon may move, and wants it to stay.
func (r *releases) stays(e *env, when string) {
	e.t.Helper()
	putOff := func() int {
		e.logs.mu.Lock()
		defer e.logs.mu.Unlock()
		return strings.Count(e.logs.b.String(), "the update waits")
	}
	before := putOff()
	_, commits := r.counts()
	e.gw.Update()
	e.gw.Wait(func() bool { return putOff() > before })
	if _, k := r.counts(); !e.runningStill() || k != commits {
		e.t.Fatalf("updated %s", when)
	}
}

// moves has the gateway say so once more, and wants the daemon to end for the update with nothing left to say.
func (r *releases) moves(e *env, version string) {
	e.t.Helper()
	_, before := r.counts()
	e.gw.Update()
	if err := e.exited(0); !errors.Is(err, ErrUpdate) {
		e.t.Fatalf("Run returned %v", err)
	}
	if _, k := r.counts(); k != before+1 || r.committed[before] != version {
		e.t.Fatalf("committed %v, want %s at the end", r.committed, version)
	}
	if e.d.link.Unacked() != 0 {
		e.t.Fatal("exited with unacknowledged frames")
	}
}

// TestTheDaemonFetchesTheNextRelease: the daemon fetches the release that a Welcome names at once, whatever runs, and says
// in its heartbeats that it has it. What it could not fetch, it tries again, each time after a longer wait.
func TestTheDaemonFetchesTheNextRelease(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	r := newReleases(e)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	beat := func(want string, downloads int, next func()) {
		t.Helper()
		before := e.gw.Heartbeats()
		next()
		e.gw.Wait(func() bool { return e.gw.Heartbeats() > before && e.gw.Fetched() == want })
		if n, k := r.counts(); n != downloads || k != 0 {
			t.Fatalf("the heartbeat names %q after %d downloads and %d commits, want %d downloads", want, n, k, downloads)
		}
	}
	later := func() { e.clk.Advance(HeartbeatInterval) }
	download := func(n int) {
		t.Helper()
		e.gw.Wait(func() bool { got, _ := r.counts(); return got == n })
	}

	e.gw.SetDaemonRelease("0.1.0") // the running release: nothing to do
	beat("", 0, e.reconnect)
	e.gw.SetDaemonRelease("v0.2.0")
	e.reconnect()
	download(1)
	beat("", 1, later)

	// Turns go on while the daemon fetches, and after it could not.
	m := e.gw.UserText("ses_1", "during the wait")
	c := a.NextCall(t)
	if c.Method != "Deliver" || c.IDs()[0] != m {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
	c.Return(nil)
	r.gate <- errors.New("network down")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	m = e.gw.UserText("ses_1", "a new turn")
	if c = a.NextCall(t); c.Method != "StartTurn" || c.IDs()[0] != m {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)

	tries := 1
	for _, wait := range []string{"1s", "2s", "4s", "8s", "16s", "32s"} {
		e.gw.Wait(func() bool { return e.logged("v0.2.0", "network down", "wait="+wait) })
		pause, _ := time.ParseDuration(wait)
		tries++
		e.gw.Wait(func() bool { e.clk.Advance(pause); n, _ := r.counts(); return n == tries })
		r.gate <- errors.New("network down")
	}
	e.gw.Wait(func() bool { return e.logged("v0.2.0", "network down", "wait=1m0s") })

	// Any other release than its own is one to move to.
	e.gw.SetDaemonRelease("v0.0.9")
	e.reconnect()
	tries++
	download(tries)
	beat("", tries, later)
	beat("v0.0.9", tries, func() { r.gate <- nil })
	beat("v0.0.9", tries, later)
	beat("v0.0.9", tries, e.reconnect)
	e.gw.SetDaemonRelease("0.1.0")
	beat("", tries, e.reconnect)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.settle()
	r.stays(e, "to a release that the gateway does not name any more")
}

// TestTheUpdateWaitsForWhatTheDaemonKnows: the gateway says when to move, and what it cannot know yet, the daemon looks for
// itself. It then ends with everything said. A release that it cannot make current leaves it running.
func TestTheUpdateWaitsForWhatTheDaemonKnows(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	r := newReleases(e)
	close(r.gate)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	r.stays(e, "with no release to move to")
	r.fetch(e, "v0.2.0")
	a, _ := e.running("ses_1")
	r.stays(e, "during a turn")
	e.gw.HoldAcks(true)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	r.stays(e, "before the gateway had acknowledged everything")
	e.gw.HoldAcks(false)
	e.settle()
	e.d.Hold("test", holdreport.Report{TouchAge: new(time.Duration)})
	r.stays(e, "during a hold")
	e.clk.Advance(HoldPeriod)
	e.dir.sending.Store(true)
	r.stays(e, "while a commit was on its way")
	e.dir.sending.Store(false)

	r.commits <- errors.New("disk full")
	e.gw.Update()
	e.gw.Wait(func() bool { _, k := r.counts(); return k == 1 })
	m := e.gw.UserText("ses_1", "after the failed commit")
	c := a.NextCall(t)
	if c.Method != "StartTurn" || c.IDs()[0] != m {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)
	e.settle()
	e.gw.Wait(func() bool { n, _ := r.counts(); return n == 2 })
	r.moves(e, "v0.2.0")
	if !a.Closed() {
		t.Fatal("the adapter is open after the update")
	}
}

// TestTheUpdateWaitsForAnApply: a Welcome names a newer release and another live version for an idle session's open adapter.
func TestTheUpdateWaitsForAnApply(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	r := newReleases(e)
	close(r.gate)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	e.settle()

	gate := make(chan struct{})
	a.SetSetGate(gate)
	e.gw.SetDown(true)
	e.gw.Wait(func() bool { return !e.gw.Connected() })
	applied := len(e.configLog("ses_1"))
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m-new")})
	e.gw.SetDown(false)
	r.fetch(e, "v0.2.0")
	r.stays(e, "during the apply")
	close(gate)
	e.gw.Wait(func() bool { return len(e.configLog("ses_1")) > applied })
	e.settle()
	r.moves(e, "v0.2.0")
}

func TestARefusedDaemonMovesAtOnce(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	r := newReleases(e)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.gw.SetDaemonRelease("v0.2.0")
	e.gw.SetProtocol(fakegateway.Protocol + 1)
	e.gw.Disconnect()
	e.gw.Wait(func() bool {
		e.clk.Advance(time.Second)
		n, _ := r.counts()
		return n == 1
	})
	e.welcomedAfter(func() { e.gw.SetProtocol(fakegateway.Protocol) })
	r.gate <- nil
	e.gw.Wait(func() bool { return e.gw.Fetched() == "v0.2.0" })
	if _, k := r.counts(); !e.runningStill() || k != 0 {
		t.Fatal("updated during a turn for a gateway that takes the daemon")
	}

	close(r.gate)
	r.commits <- errors.New("disk full")
	e.d.Hold("test", holdreport.Report{Execs: 1})
	e.gw.HoldAcks(true)
	a.Emit(textMessage("main", "nobody has acknowledged this"))
	e.gw.WaitLog("ses_1", "message.created main assistant.text")
	e.gw.SetProtocol(fakegateway.Protocol + 1)
	e.gw.Disconnect()
	if err := e.exited(time.Second); !errors.Is(err, ErrUpdate) {
		t.Fatalf("Run returned %v", err)
	}
	if n, k := r.counts(); n != 2 || k != 2 || !a.Closed() {
		t.Fatalf("ended after %d downloads and %d commits, with the adapter closed: %v", n, k, a.Closed())
	}

	e.gw.HoldAcks(false)
	e.gw.SetProtocol(fakegateway.Protocol)
	e.boot(linkv1.Start_START_UPDATE)
	e.gw.WaitLog("ses_1", "session.turn.ended main interrupted daemon_update summary=null")
}
