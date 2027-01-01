// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// route carries connections to the gateway. A pause leaves the ones that are open dead, and tells neither end. While it
// is blocked, it closes all of them, old and new.
type route struct {
	mu      sync.Mutex
	dead    chan struct{}
	conns   []net.Conn
	blocked bool
}

func (r *route) to(t *testing.T, gateway string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	r.dead = make(chan struct{})
	go func() {
		for {
			near, err := ln.Accept()
			if err != nil {
				return
			}
			far, err := net.Dial("tcp", gateway)
			if err != nil {
				near.Close()
				continue
			}
			t.Cleanup(func() { near.Close(); far.Close() })
			r.mu.Lock()
			if r.blocked {
				near.Close()
				far.Close()
			}
			r.conns = append(r.conns, near, far)
			go carry(near, far, r.dead)
			go carry(far, near, r.dead)
			r.mu.Unlock()
		}
	}()
	return ln.Addr().String()
}

func carry(from, to net.Conn, dead <-chan struct{}) {
	b := make([]byte, 32<<10)
	for {
		n, err := from.Read(b)
		select {
		case <-dead:
			if err != nil {
				return
			}
			continue
		default:
		}
		to.Write(b[:n])
		if err != nil {
			to.Close()
			return
		}
	}
}

func (r *route) pause() {
	r.mu.Lock()
	defer r.mu.Unlock()
	close(r.dead)
	r.dead = make(chan struct{})
}

func (r *route) block() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked = true
	for _, c := range r.conns {
		c.Close()
	}
}

func (r *route) unblock() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked = false
}

func TestAResumedSandboxDialsTheGatewayAnew(t *testing.T) {
	gw := fakegateway.New(t, "agt_run")
	gw.SetDirectory(map[string]string{"paddock.yaml": "config: {}\n"})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gw.Serve(ln)
	var r route
	bin := build(t)
	paths, supervise := supervised(t, bin, "PADDOCK_AGENT_ID=agt_run", "PADDOCK_GATEWAY_ADDR="+r.to(t, ln.Addr().String()), daemon.ToolAddrEnv+"=127.0.0.1:0")
	if err := errors.Join(os.MkdirAll(filepath.Dir(paths.CurrentBinary()), 0o755), os.Symlink(bin, paths.CurrentBinary())); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			log, err := os.ReadFile(paths.DaemonLogFile())
			t.Logf("paddockd.log: %v\n%s", err, log)
		}
	})
	supervise("--wake=1")
	for began := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(paths.PaddockHome(), "paddock.yaml")); err == nil {
			break
		}
		if time.Since(began) > time.Minute {
			t.Fatal("paddockd has not taken the gateway's Welcome")
		}
	}

	r.pause()
	supervise("--wake=2")
	gw.Wait(func() bool { return len(gw.Hellos()) == 2 })

	// After the eighth try that failed, the daemon waits 12.8 s, which is longer than gw.Wait does.
	tries := func() int {
		log, _ := os.ReadFile(paths.DaemonLogFile())
		return bytes.Count(log, []byte("link: disconnected"))
	}
	before := tries()
	r.block()
	for began := time.Now(); tries() < before+8; time.Sleep(20 * time.Millisecond) {
		if time.Since(began) > time.Minute {
			t.Fatalf("paddockd has tried %d times to reach the gateway, want 8", tries()-before)
		}
	}
	r.unblock()
	supervise("--wake=3")
	gw.Wait(func() bool { return len(gw.Hellos()) == 3 })

	for _, h := range gw.Hellos() {
		if h.GetInstanceId() != gw.Hellos()[0].GetInstanceId() {
			t.Error("another paddockd said Hello")
		}
	}
}

func TestAWakeStartsTheDaemonAgain(t *testing.T) {
	gw := fakegateway.New(t, "agt_run")
	gw.SetDirectory(map[string]string{"paddock.yaml": "config: {}\n"})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gw.Serve(ln)
	bin := build(t)
	paths, _ := supervised(t, bin)
	if err := errors.Join(os.MkdirAll(filepath.Dir(paths.CurrentBinary()), 0o755), os.Symlink(bin, paths.CurrentBinary())); err != nil {
		t.Fatal(err)
	}
	for i, start := range []linkv1.Start{linkv1.Start_START_FIRST_BOOT, linkv1.Start_START_RESTART} {
		restart := exec.Command(bin, "restart", fmt.Sprintf("--wake=%d", i+1))
		restart.Env = append(os.Environ(), "PADDOCK_ROOT="+paths.Root, "PADDOCK_SANDBOX_ADDR=127.0.0.1:0", "PADDOCK_AGENT_ID=agt_run",
			"PADDOCK_GATEWAY_ADDR="+ln.Addr().String(), daemon.ToolAddrEnv+"=127.0.0.1:0")
		if out, err := restart.CombinedOutput(); err != nil || !strings.HasPrefix(string(out), fmt.Sprintf("wake=%d\n", i)) {
			t.Fatalf("restart %d: %v\n%s", i+1, err, out)
		}
		gw.Wait(func() bool {
			return slices.ContainsFunc(gw.Hellos(), func(h *linkv1.Hello) bool { return h.GetStart() == start })
		})
	}
}
