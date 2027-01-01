// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

func TestResumeRetiresOnlyIdleModelConnections(t *testing.T) {
	closed := make(chan string, 8)
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.RemoteAddr)
	}))
	up.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			closed <- c.RemoteAddr().String()
		}
	}
	up.Start()
	t.Cleanup(up.Close)
	e, file := modelEnv(t, false, up.URL)
	writeCredential(t, file, "test-credential")
	e.gw.SetSandboxResumes(4)
	e.reconnect()
	a, _ := e.running("ses_1")
	m := a.Launch.Model
	id := func(url, token string) string {
		t.Helper()
		r := modelRequest(t, url+"/v1/messages", token)
		defer r.Body.Close()
		b, err := io.ReadAll(r.Body)
		if err != nil || r.StatusCode != http.StatusOK || len(b) == 0 {
			t.Fatalf("request: status %d, read error %v", r.StatusCode, err)
		}
		return string(b)
	}
	first := id(m.BaseURL, m.Token)
	other := id(up.URL, "")
	e.reconnect()
	if id(m.BaseURL, m.Token) != first {
		t.Fatal("a reconnect without a resume dropped the model connection")
	}
	e.gw.SetSandboxResumes(7)
	e.reconnect()
	select {
	case got := <-closed:
		if got != first {
			t.Fatalf("closed %s, want only model connection %s", got, first)
		}
	case <-time.After(time.Minute):
		t.Fatal("the idle model connection stayed open")
	}
	next := id(m.BaseURL, m.Token)
	if next == first || id(up.URL, "") != other {
		t.Fatal("the model pool must change without disturbing a separate connection to the same server")
	}
	for _, count := range []uint64{2, 7} {
		e.gw.SetSandboxResumes(count)
		e.reconnect()
		if id(m.BaseURL, m.Token) != next {
			t.Fatalf("count %d retired the pool without a new resume", count)
		}
	}
}

func TestResumeDoesNotReuseAnActiveHTTP2Connection(t *testing.T) {
	release := make(chan struct{})
	closed := make(chan string, 4)
	var requests atomic.Int32
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.Header.Get("Authorization") != "Bearer placeholder" {
			t.Error("expected HTTP/2 and an injection placeholder")
		}
		n := requests.Add(1)
		w.Header().Set("X-Connection", r.RemoteAddr)
		w.(http.Flusher).Flush()
		if n == 1 {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		io.WriteString(w, "done")
	}))
	up.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			closed <- c.RemoteAddr().String()
		}
	}
	up.EnableHTTP2 = true
	up.StartTLS()
	t.Cleanup(up.Close)
	e, _ := modelEnv(t, true, up.URL)
	e.d.post(func() { e.d.models = up.Client().Transport.(*http.Transport).Clone() })
	a, _ := e.running("ses_1")
	m := a.Launch.Model
	if m.BaseURL != e.d.tools.base+"/models/ses_1" {
		t.Fatal("an injected endpoint bypassed the daemon's pool")
	}
	request := func() *http.Response { return modelRequest(t, m.BaseURL+"/v1/messages", m.Token) }
	finish := func(resp *http.Response) {
		t.Helper()
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || string(b) != "done" {
			t.Fatalf("stream ended with %q, %v", b, err)
		}
	}
	e.gw.SetSandboxResumes(1)
	e.gw.Disconnect()
	e.gw.Wait(func() bool { return !e.d.link.Connected() })
	first := request()
	defer first.Body.Close()
	old := first.Header.Get("X-Connection")
	e.reconnect()
	second := request()
	finish(second)
	fresh := second.Header.Get("X-Connection")
	if fresh == old || old == "" || fresh == "" {
		t.Fatalf("new request reused the pre-resume connection: %q, %q", old, fresh)
	}
	close(release)
	finish(first)
	select {
	case got := <-closed:
		if got != old {
			t.Fatalf("released %s, want retired connection %s", got, old)
		}
	case <-time.After(time.Minute):
		t.Fatal("the retired connection was not released after its stream finished")
	}
	third := request()
	finish(third)
	if third.Header.Get("X-Connection") != fresh || requests.Load() != 3 {
		t.Fatalf("old stream completion disturbed the new pool or replayed a request: %d requests", requests.Load())
	}
}

func TestResumeLeavesAnotherProcessConnected(t *testing.T) {
	const key = "PADDOCK_TEST_RESUME_ECHO_PORT"
	if port := os.Getenv(key); port != "" {
		c, err := net.Dial("tcp", "127.0.0.1:"+port)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		for range 2 {
			var b [1]byte
			if _, err := io.ReadFull(c, b[:]); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Write(b[:]); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	e, _ := modelEnv(t, true, "https://models.example.com")
	ln := listenOn(t, "127.0.0.1:0").(*net.TCPListener)
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestResumeLeavesAnotherProcessConnected$")
	cmd.Env = []string{key + "=" + port, "HOME=" + t.TempDir()}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	deadline, _ := ctx.Deadline()
	ln.SetDeadline(deadline)
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(deadline)
	for i := range 2 {
		if i == 1 {
			e.gw.SetSandboxResumes(1)
			e.reconnect()
		}
		var b [1]byte
		if _, err := c.Write([]byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(c, b[:]); err != nil || b[0] != byte(i) {
			t.Fatalf("independent process lost its connection: %v", err)
		}
	}
}
