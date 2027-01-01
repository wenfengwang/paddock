// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.paddockai.dev/paddock"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/linkcut"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const (
	thisRelease = "0.0.0-dev"
	nextRelease = "9.9.0"
)

var nextPaddockd = sync.OnceValues(func() (string, error) { return buildWithFakes("paddockd-next", "-X main.version="+nextRelease) })

// startChainWithRelease is a chain whose gateway names a release of paddockd: the same program once more. The counter says how
// often it was fetched.
func startChainWithRelease(t *testing.T) (*chain, *atomic.Int32) {
	t.Helper()
	next, err := nextPaddockd()
	if err != nil {
		t.Fatal(err)
	}
	fetched := new(atomic.Int32)
	releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+nextRelease+"/paddockd" {
			http.NotFound(w, r)
			return
		}
		fetched.Add(1)
		http.ServeFile(w, r, next)
	}))
	t.Cleanup(releases.Close)
	ch := startChain(t, func(f testFile) {
		f.section("gateway")["daemon_release_version"] = nextRelease
		f["runtime"] = map[string]any{"daemon_releases_url": releases.URL}
	})
	ch.publish(t, "editions", "", edition(1, "", ""))
	return ch, fetched
}

// released lays paddockd out as in a sandbox that has releases of it, where "current" is a link, and starts it again there.
func (a *cutAgent) released() {
	a.t.Helper()
	bin := filepath.Join(a.root, sandboxlayout.BinDir)
	a.until("paddockd has fetched the release", a.exists(filepath.Join(bin, nextRelease, "paddockd")))
	lock, err := os.ReadFile(a.state("run/supervisor.lock"))
	if err := errors.Join(err, os.Rename(filepath.Join(bin, "current"), filepath.Join(bin, thisRelease)), os.Symlink(thisRelease, filepath.Join(bin, "current"))); err != nil {
		a.t.Fatal(err)
	}
	supervisor, _ := strconv.Atoi(strings.TrimSpace(string(lock)))
	before := a.daemon()
	a.signal(supervisor, syscall.SIGHUP)
	a.until("paddockd has started again", func() bool { now := a.daemon(); return now != 0 && now != before })
}

// moved waits until paddockd and the sandbox service are the next release.
func (a *cutAgent) moved() {
	a.t.Helper()
	a.saw("paddockd has moved", is("agent.daemon.upgraded", `"from":"`+thisRelease+`"`, `"to":"`+nextRelease+`"`))
	for _, lock := range []string{"run/daemon.lock", "run/sandbox.lock"} {
		a.until(lock+" is held by the next release", func() bool {
			pid, _ := os.ReadFile(a.state(lock))
			exe, _ := os.Readlink("/proc/" + strings.TrimSpace(string(pid)) + "/exe")
			return exe == filepath.Join(a.root, sandboxlayout.BinDir, nextRelease, "paddockd")
		})
	}
	if n := a.count(is("agent.daemon.upgraded")); n != 1 {
		a.t.Errorf("paddockd was updated %d times", n)
	}
}

// cutUpdate has a message and an event arrive while paddockd is at a place on its way to the next release, and cuts there.
func (a *cutAgent) cutUpdate(p linkcut.Place, c cut) {
	entry := a.entries()["work"]
	_, r := a.ask(nil, "before")
	a.released()
	held := a.ch.link.Hold(a.id, p.Held)
	select {
	case <-held.Fired():
	case <-time.After(90 * time.Second):
		a.t.Fatalf("not seen: %s", p.Name)
	}
	a.send(&r.SessionID, "at that moment")
	a.posts.Go(func() {
		if status, _, answer := request(a.t, "POST", *entry.URL, "", `{"n":1}`); status != 200 {
			a.t.Errorf("the sender of the event is answered %d %s", status, answer)
		}
	})
	a.saw("the event is stored", is("agent.inbox.received"))
	c.make(a, held.Release)

	a.saw("the message is done", new(told).ends("at that moment"))
	a.saw("the message of the event is done", new(told).ends(doing(1)))
	a.moved()
	if got, _ := a.ask(&r.SessionID, "after"); got != "echo: after" {
		a.t.Errorf("after the update the agent says %q", got)
	}
	a.posts.Wait()
	a.once("at that moment", "at that moment")
	a.once(doing(1), "[inbox work, event 000001: ~/.paddock/status/inbox/work/000001.json]\n"+doing(1))
	received, handled, interrupted := a.count(is("agent.inbox.received")), a.count(is("agent.inbox.handled")), a.count(is("session.turn.ended", "interrupted"))
	if received != 1 || handled != 1 || interrupted != 0 {
		a.t.Errorf("the event was received %d times and handled %d times, and %d turns were interrupted", received, handled, interrupted)
	}
	if c.name == nothing.name {
		at := func(match func(paddock.Event) bool) int { return slices.IndexFunc(a.seen, match) }
		if at(is("agent.daemon.upgraded")) > at(new(told).taken("at that moment")) {
			a.t.Error("the paddockd that went took the message")
		}
	}
}

func TestAnUpdateOfPaddockd(t *testing.T) {
	t.Parallel()
	ch, fetched := startChainWithRelease(t)
	agents := 0
	run := func(name string, do func(a *cutAgent)) {
		agents++
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			do(ch.cutAgent(t))
		})
	}
	t.Cleanup(func() {
		if n := int(fetched.Load()); n != agents {
			t.Errorf("%d agents have fetched the release %d times", agents, n)
		}
	})
	for i, cuts := range [][]cut{{nothing, kill, unlink, redial, sleep}, {nothing, unlink, redial}} {
		for _, c := range cuts {
			run(linkcut.Update[i].Name+"/"+c.name, func(a *cutAgent) { a.cutUpdate(linkcut.Update[i], c) })
		}
	}
	run("a child thread runs", func(a *cutAgent) {
		a.released()
		word := ch.link.Hold(a.id, linkcut.Update[0].Held)
		r := a.send(nil, "child")
		a.wait("the main turn has ended", is("session.turn.ended", "completed"))
		select {
		case <-word.Fired():
			a.t.Error("paddockd is told to move while a child thread runs")
		case <-time.After(40 * time.Second):
		}
		word.Release()
		if _, err := a.c.Session(r.SessionID).Stop(context.Background(), paddock.StopRequest{Target: &paddock.StopTarget{ThreadID: paddock.Ptr("sub-1")}}); err != nil {
			a.t.Fatal(err)
		}
		a.wait("the child thread has ended", is("session.thread.ended", "stopped"))
		a.moved()
	})
	run("the gateway refuses paddockd during work", func(a *cutAgent) {
		a.released()
		r := a.send(nil, "child")
		a.wait("the child thread runs", func(e paddock.Event) bool {
			return string(e.Type) == "session.turn.started" && e.ThreadID != nil && *e.ThreadID == "sub-1"
		})
		a.wait("the turn runs", is("message.accepted", a.send(&r.SessionID, "wait").MessageID))
		ch.link.Hold(a.id, func(m proto.Message) bool {
			f, _ := m.(*linkv1.DaemonFrame)
			if h := f.GetHello(); h.GetDaemonVersion() == thisRelease {
				h.ProtocolVersion--
			}
			return false
		})
		ch.link.Cut(a.id, 0)
		a.moved()
		a.wait("the turn is cut off", is("session.turn.ended", "interrupted", "daemon_update"))
		a.wait("the agent is told what it was given", is("message.queued", `"interrupted"`, `missing above:\n\nwait"`))
		a.wait("the turn goes on", is("session.turn.started", "system"))
		a.wait("the turn is over", is("session.turn.ended", "completed"))
		a.sleeps()
	})
}

// TestTheServerStopsAndStartsAtAnUpdate: the gateway that has said when to move is gone before paddockd hears it.
func TestTheServerStopsAndStartsAtAnUpdate(t *testing.T) {
	t.Parallel()
	ch, fetched := startChainWithRelease(t)
	ch.cutAgent(t).cutUpdate(linkcut.Update[0], cut{make: func(a *cutAgent, resume func()) {
		a.posts.Wait()
		ch.stop()
		resume()
		ch.start()
	}})
	if n := fetched.Load(); n != 1 {
		t.Errorf("the release was fetched %d times", n)
	}
}
