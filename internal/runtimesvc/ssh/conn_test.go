// SPDX-License-Identifier: AGPL-3.0-only

package ssh

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh/sshtest"
)

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Minute):
		t.Fatalf("no %s", what)
	}
}

// dropNext drops the connections once the next command runs.
func dropNext(t *testing.T, s *testServer) {
	before := len(s.Ran())
	go func() {
		for len(s.Ran()) == before && t.Context().Err() == nil {
			time.Sleep(time.Millisecond)
		}
		s.DropAll()
	}()
}

func TestOneConnectionUntilClose(t *testing.T) {
	s := startServer(t)
	p := testProvider(t, s.config("root"))
	for range 3 {
		if res, err := p.root(t.Context(), "echo ok", nil); err != nil || res.Stdout != "ok\n" {
			t.Fatalf("root = %+v, %v", res, err)
		}
	}
	waitFor(t, s.Accepted, "connection")
	if len(s.Accepted) != 0 || len(s.Closed) != 0 {
		t.Fatalf("%d connections more, %d closed", len(s.Accepted), len(s.Closed))
	}
	p.Close()
	waitFor(t, s.Closed, "close")
}

func TestAfterAnErrorTheNextCallConnectsAgain(t *testing.T) {
	s := startServer(t)
	p := testProvider(t, s.config("root"))
	works := func() {
		t.Helper()
		if res, err := p.root(t.Context(), "echo ok", nil); err != nil || res.Stdout != "ok\n" {
			t.Fatalf("root = %+v, %v", res, err)
		}
		waitFor(t, s.Accepted, "connection")
	}
	fails := func(ctx context.Context, script string) {
		t.Helper()
		if _, err := p.root(ctx, script, nil); sandboxtest.Sort(err) != sandboxtest.Again {
			t.Fatalf("root = %v, want: %s", err, sandboxtest.Again)
		}
		waitFor(t, s.Closed, "close")
	}
	works()
	s.DropAll()
	fails(t.Context(), "true")
	works()
	dropNext(t, s)
	fails(t.Context(), "sleep 60")
	works()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	fails(ctx, "sleep 10")
	works()
	s.SetSessions("refuse")
	fails(t.Context(), "true")
	s.SetSessions("")
	works()
}

func TestHostKeyPinned(t *testing.T) {
	refused := func(t *testing.T, s *testServer, c Config) {
		t.Helper()
		before := len(s.Ran())
		_, err := testProvider(t, c).root(t.Context(), "true", nil)
		if r, ok := errors.AsType[*sandbox.Refused](err); !ok || r.Field != "hostKey" {
			t.Fatalf("a script on a machine with another host key = %v, want it refused for the host key", err)
		}
		if len(s.Ran()) != before {
			t.Fatalf("commands ran on a machine with another host key: %q", s.Ran())
		}
	}
	s := startServer(t)
	other, _ := sshtest.NewKey(t)
	cfg, old := s.config("root"), s.HostKey()
	s.SetHostKey(other)
	refused(t, s, cfg)

	changed := s.config("root")
	if res, err := testProvider(t, changed).root(t.Context(), "echo new", nil); err != nil || res.Stdout != "new\n" {
		t.Fatalf("a script with the changed hostKey = %+v, %v", res, err)
	}
	s.SetHostKey(old)
	refused(t, s, changed)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ofAnotherKind, err := gossh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	s.SetHostKey(ofAnotherKind)
	refused(t, s, cfg)
	if _, err := testProvider(t, s.config("root")).root(t.Context(), "true", nil); err != nil {
		t.Fatalf("a script on a machine with the configured RSA key: %v", err)
	}
}

func TestARefusedLoginIsTriedAgain(t *testing.T) {
	s := startServer(t)
	cfg := s.config("root")
	_, otherPEM := sshtest.NewKey(t)
	cfg.PrivateKey = string(otherPEM)
	p := testProvider(t, cfg)
	if _, err := p.root(t.Context(), "true", nil); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("a script with a key that the machine refuses = %v, want: %s", err, sandboxtest.Again)
	}
	if r, ok := errors.AsType[*sandbox.Refused](p.Probe(t.Context())); !ok || r.Field != "privateKey" {
		t.Fatalf("a probe with a key that the machine refuses = %v", r)
	}
}

func TestChannelOpenEndsWhenTheConnectionBreaks(t *testing.T) {
	s := startServer(t)
	p := testProvider(t, s.config("root"))
	for round := range 200 {
		client, err := p.connection(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, s.Accepted, "connection")
		var wg sync.WaitGroup
		stuck := make(chan struct{}, 32)
		for range 32 {
			wg.Go(func() {
				for {
					done := make(chan error, 1)
					go func() {
						_, _, err := client.OpenChannel("paddock-none", nil)
						done <- err
					}()
					select {
					case err := <-done:
						if _, refused := errors.AsType[*gossh.OpenChannelError](err); !refused {
							return
						}
					case <-time.After(time.Minute):
						stuck <- struct{}{}
						return
					}
				}
			})
		}
		time.Sleep(5 * time.Millisecond)
		s.DropAll()
		wg.Wait()
		p.Close()
		if len(stuck) > 0 {
			t.Fatalf("round %d: a channel open on a broken connection never ended", round)
		}
	}
}

func TestRunRootAsRoot(t *testing.T) {
	s := startServer(t)
	p := testProvider(t, s.config("root"))
	res, err := p.root(context.Background(), `printf '%s|%s' "$1" "$2"; echo oops >&2; exit 3`, nil, "it's", "two words")
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || res.Stdout != "it's|two words" || res.Stderr != "oops\n" {
		t.Fatalf("root = %+v", res)
	}
	if got := s.Ran(); len(got) != 1 || strings.HasPrefix(got[0], "sudo") {
		t.Fatalf("commands = %q, want one without sudo", got)
	}
}

func TestRunRootThroughSudo(t *testing.T) {
	s := startServer(t)
	s.SetExec(func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
		rest, ok := strings.CutPrefix(cmd, "sudo -n -- ")
		if !ok {
			io.WriteString(stderr, "no sudo")
			return 99
		}
		return s.Shell(rest, stdin, stdout, stderr)
	})
	p := testProvider(t, s.config("paddock"))
	res, err := p.root(context.Background(), "echo ok", nil)
	if err != nil || res.ExitCode != 0 || res.Stdout != "ok\n" {
		t.Fatalf("RunRoot = %+v, %v", res, err)
	}
}

func TestAnUploadCutShortIsAnError(t *testing.T) {
	s, root := testMachine(t)
	p := testProvider(t, s.config("root"))
	id, err := p.Create(t.Context(), sandbox.CreateRequest{Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	defer pw.Close()
	file := sandbox.UploadPath()
	done := make(chan error, 1)
	go func() {
		_, err := p.on(context.Background(), id, uploadScript, pr, file)
		done <- err
	}()
	pw.Write([]byte("exit 9"))
	for {
		if b, _ := os.ReadFile(filepath.Join(root, file)); len(b) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.Close()
	if err := <-done; sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("an upload whose connection broke = %v, want: %s", err, sandboxtest.Again)
	}
	if err := sandboxtest.Write(t.Context(), p, id, sandbox.Files{Keys: "k"}); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(filepath.Join(root, filepath.Dir(file))); len(left) != 0 {
		t.Fatalf("what was cut short is left: %v", left)
	}
}

func TestDetachedProcessOutlivesTheConnection(t *testing.T) {
	s := startServer(t)
	p := testProvider(t, s.config("root"))
	ctx := context.Background()
	dir := t.TempDir()
	beat := filepath.Join(dir, "beat")
	res, err := p.root(ctx, `setsid sh -c 'while :; do echo x >>"$0"; sleep 0.05; done' "$1" </dev/null >/dev/null 2>&1 & echo $!
until [ -s "$1" ]; do sleep 0.01; done`, nil, beat)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("root = %+v, %v", res, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(res.Stdout))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	dropNext(t, s)
	if _, err := p.root(ctx, "sleep 60", nil); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("a script cut by the broken connection = %v, want: %s", err, sandboxtest.Again)
	}
	size := func() int64 {
		fi, err := os.Stat(beat)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	n := size()
	for deadline := time.Now().Add(time.Minute); size() <= n; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the detached process stopped with the connection")
		}
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("the detached process: %v", err)
	}
}

func TestSilentMachineTimesOut(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		var held []net.Conn
		defer func() {
			for _, nc := range held {
				nc.Close()
			}
		}()
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			held = append(held, nc)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	s := startServer(t)
	cfg := s.config("root")
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	cfg.Host = host
	cfg.Port, _ = strconv.Atoi(port)
	p := testProvider(t, cfg)
	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := p.root(short, "true", nil); sandboxtest.Sort(err) != sandboxtest.Again || time.Since(start) >= handshakeTimeout {
		t.Fatalf("a script past its deadline on a silent machine = %v after %v, want: %s, at the deadline", err, time.Since(start), sandboxtest.Again)
	}
	defer func(d time.Duration) { handshakeTimeout = d }(handshakeTimeout)
	handshakeTimeout = time.Second
	start = time.Now()
	if _, err := p.root(context.Background(), "true", nil); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("a script on a silent machine = %v, want: %s", err, sandboxtest.Again)
	}
	if d := time.Since(start); d > time.Minute {
		t.Fatalf("a script on a silent machine took %v, want the handshake's bound", d)
	}
}

// silent is a connection to a machine that answers nothing.
type silent struct {
	gossh.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *silent) SendRequest(string, bool, []byte) (bool, []byte, error) { return false, nil, c.Wait() }

func (c *silent) Wait() error { <-c.closed; return io.EOF }

func (c *silent) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func TestTheConnectionOfASilentMachineIsClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channels, requests, ended := make(chan gossh.NewChannel), make(chan *gossh.Request), make(chan struct{})
		close(channels)
		close(requests)
		began := time.Now()
		go func() {
			watch(gossh.NewClient(&silent{closed: make(chan struct{})}, channels, requests))
			close(ended)
		}()
		select {
		case <-ended:
		case <-time.After(time.Hour):
			t.Fatal("the connection is still watched after an hour")
		}
		if d := time.Since(began); d != keepaliveInterval+keepaliveTimeout {
			t.Fatalf("the connection was closed after %s", d)
		}
	})
}

func TestSessionOpenKeepsTheDeadline(t *testing.T) {
	s := startServer(t)
	p := testProvider(t, s.config("root"))
	if _, err := p.root(context.Background(), "true", nil); err != nil {
		t.Fatal(err)
	}
	s.SetSessions("stall")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := p.root(ctx, "true", nil); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("a script on a machine that stopped answering = %v, want: %s", err, sandboxtest.Again)
	}
	if d := time.Since(start); d > keepaliveInterval {
		t.Fatalf("the script returned %v after its deadline", d-200*time.Millisecond)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := p.root(ctx, "true", nil); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("a write on a machine that stopped answering = %v, want: %s", err, sandboxtest.Again)
	}
}

func TestRunWithItsOutputHeldOpenEndsWithItsContext(t *testing.T) {
	s := startServer(t)
	p := testProvider(t, s.config("root"))
	pid := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		if b, err := os.ReadFile(pid); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				syscall.Kill(n, syscall.SIGKILL)
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.root(ctx, "sleep 120 & echo $! > "+pid+"; echo started", nil)
	if took := time.Since(start); took > time.Minute {
		t.Fatalf("the script took %s after its context ended", took)
	}
	if sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("a script with its output held open = %v, want: %s", err, sandboxtest.Again)
	}
}
