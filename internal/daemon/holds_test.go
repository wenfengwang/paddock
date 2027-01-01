// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (e *env) heldBy() []string {
	e.t.Helper()
	w := e.gw.Request(linkv1.Query_QUERY_WORK, e.clk.Now().Add(time.Hour), waitReply).GetResult().GetWork()
	if w.GetHolds() == nil || w.GetHold() != (len(w.GetHolds().GetValues()) > 0) {
		e.t.Fatalf("work %v: hold and holds disagree", w)
	}
	return w.GetHolds().GetValues()
}

func TestSandboxServiceHolds(t *testing.T) {
	dir, err := os.MkdirTemp("", "holds")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "d.sock")
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.holds = func() net.Listener {
		ln, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	e.boot(linkv1.Start_START_FIRST_BOOT)
	hold := func() bool { return len(e.heldBy()) > 0 }
	want := func(names ...string) {
		t.Helper()
		if got := e.heldBy(); !slices.Equal(got, names) {
			t.Fatalf("holds %v, want %v", got, names)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := holdreport.NewClient(path, e.clk)
	go c.Run(ctx)
	report := func(execs, ptys int, touch bool) {
		t.Helper()
		e.gw.Wait(func() bool { _, err := c.Report(execs, ptys, touch); return err == nil })
	}

	report(0, 0, false)
	if hold() {
		t.Fatal("a hold with nothing running")
	}
	want()
	report(1, 0, false)
	e.clk.Advance(time.Hour)
	if !hold() {
		t.Fatal("no hold while an exec runs")
	}
	want("exec")
	report(0, 1, false)
	if !hold() {
		t.Fatal("no hold while a client is attached to a PTY")
	}
	want("pty")
	report(1, 1, true)
	want("exec", "pty", "activity")
	report(0, 0, true)
	e.clk.Advance(HoldPeriod - time.Second)
	if !hold() {
		t.Fatal("no hold within the period after PTY output")
	}
	want("activity")
	e.clk.Advance(time.Second)
	if hold() {
		t.Fatal("a hold past the period")
	}

	e.dir.sending.Store(true)
	want("commit")
	report(1, 1, false)
	want("exec", "pty", "commit")
	e.dir.sending.Store(false)

	report(2, 0, false)
	cancel()
	e.gw.Wait(func() bool { return !hold() })

	age := HoldPeriod - time.Minute
	e.d.Hold("resent", holdreport.Report{TouchAge: &age})
	e.clk.Advance(time.Minute - time.Second)
	if !hold() {
		t.Fatal("no hold for the rest of the period of a resent touch")
	}
	e.clk.Advance(time.Second)
	if hold() {
		t.Fatal("a resent touch held past its period")
	}
}
