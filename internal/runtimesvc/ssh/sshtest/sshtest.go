// SPDX-License-Identifier: AGPL-3.0-only

package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	gossh "golang.org/x/crypto/ssh"

	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

type Exec func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int

type Server struct {
	Addr     string
	Listener net.Listener
	Accepted chan struct{}
	Closed   chan struct{}

	userKey []byte

	mu       sync.Mutex
	anyKey   bool
	hostKey  gossh.Signer
	commands []string
	conns    []gossh.Conn
	exec     Exec
	sessions string
	env      []string
	replace  []string
	forward  func(addr string) string
}

func NewKey(t testing.TB) (gossh.Signer, []byte) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return signer, pem.EncodeToMemory(block)
}

func Start(t testing.TB) *Server {
	t.Helper()
	hostKey, _ := NewKey(t)
	user, userKey := NewKey(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Addr: ln.Addr().String(), Listener: ln, userKey: userKey, hostKey: hostKey,
		Accepted: make(chan struct{}, 100), Closed: make(chan struct{}, 100)}
	allowed := user.PublicKey().Marshal()
	t.Cleanup(func() {
		ln.Close()
		s.DropAll()
	})
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			cfg := &gossh.ServerConfig{PublicKeyCallback: func(_ gossh.ConnMetadata, k gossh.PublicKey) (*gossh.Permissions, error) {
				s.mu.Lock()
				anyKey := s.anyKey
				s.mu.Unlock()
				if !anyKey && string(k.Marshal()) != string(allowed) {
					return nil, errors.New("unknown key")
				}
				return nil, nil
			}}
			s.mu.Lock()
			cfg.AddHostKey(s.hostKey)
			s.mu.Unlock()
			go s.serve(nc, cfg)
		}
	}()
	return s
}

func (s *Server) Endpoint() (string, int) {
	host, port, _ := net.SplitHostPort(s.Addr)
	p, _ := strconv.Atoi(port)
	return host, p
}

func (s *Server) UserKey() string { return string(s.userKey) }

func (s *Server) HostKey() gossh.Signer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hostKey
}

func (s *Server) AuthorizedHostKey() string {
	return string(gossh.MarshalAuthorizedKey(s.HostKey().PublicKey()))
}

func (s *Server) AcceptAnyKey() {
	s.mu.Lock()
	s.anyKey = true
	s.mu.Unlock()
}

func (s *Server) InstallDaemon(t testing.TB) string {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, filepath.FromSlash(sandboxlayout.BinDir))
	if err := os.MkdirAll(filepath.Join(bin, DaemonVersion), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, DaemonVersion, "paddockd"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(DaemonVersion, filepath.Join(root, filepath.FromSlash(sandboxlayout.CurrentDir))); err != nil {
		t.Fatal(err)
	}
	s.SetEnv("PADDOCK_ROOT=" + root)
	return root
}

const DaemonVersion = "0.0.0-sshtest"

func (s *Server) SetHostKey(key gossh.Signer) {
	s.mu.Lock()
	s.hostKey = key
	s.mu.Unlock()
}

func (s *Server) DropAll() {
	s.mu.Lock()
	conns := s.conns
	s.conns = nil
	s.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

func (s *Server) SetSessions(mode string) {
	s.mu.Lock()
	s.sessions = mode
	s.mu.Unlock()
}

func (s *Server) Ran() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

func (s *Server) SetExec(run Exec) {
	s.mu.Lock()
	s.exec = run
	s.mu.Unlock()
}

func (s *Server) SetEnv(env ...string) {
	s.mu.Lock()
	s.env = append([]string(nil), env...)
	s.mu.Unlock()
}

func (s *Server) Replace(oldnew ...string) {
	s.mu.Lock()
	s.replace = append(s.replace, oldnew...)
	s.mu.Unlock()
}

func (s *Server) SetForward(forward func(addr string) string) {
	s.mu.Lock()
	s.forward = forward
	s.mu.Unlock()
}

func (s *Server) Shell(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
	return s.shell(cmd, stdin, stdout, stderr, nil)
}

func (s *Server) shell(cmd string, stdin io.Reader, stdout, stderr io.Writer, hangup <-chan struct{}) int {
	s.mu.Lock()
	env, replace := s.env, s.replace
	s.mu.Unlock()
	c := exec.Command("/bin/sh", "-c", cmd)
	if script, args, ok := RootScript(cmd); ok {
		if len(replace) > 0 {
			script = strings.NewReplacer(replace...).Replace(script)
		}
		c = exec.Command("/bin/bash", append([]string{"-c", script, "paddock"}, args...)...)
	}
	c.Env = append(os.Environ(), env...)
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		return 255
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-hangup:
			syscall.Kill(-c.Process.Pid, syscall.SIGHUP)
		case <-done:
		}
	}()
	err := c.Wait()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.ExitCode()
	}
	return 255
}

func RootScript(cmd string) (script string, args []string, ok bool) {
	words, ok := split(cmd)
	if !ok {
		return "", nil, false
	}
	if len(words) >= 3 && words[0] == "sudo" && words[1] == "-n" && words[2] == "--" {
		words = words[3:]
	}
	if len(words) < 4 || words[0] != "/bin/bash" || words[1] != "-c" {
		return "", nil, false
	}
	return words[2], words[4:], true
}

func split(cmd string) ([]string, bool) {
	var words []string
	var cur strings.Builder
	in, quoted := false, false
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		switch {
		case quoted:
			if ch == '\'' {
				quoted = false
			} else {
				cur.WriteByte(ch)
			}
		case ch == '\'':
			quoted, in = true, true
		case ch == '\\' && i+1 < len(cmd):
			i++
			cur.WriteByte(cmd[i])
			in = true
		case ch == ' ':
			if in {
				words = append(words, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteByte(ch)
			in = true
		}
	}
	if quoted {
		return nil, false
	}
	if in {
		words = append(words, cur.String())
	}
	return words, true
}

func (s *Server) serve(nc net.Conn, cfg *gossh.ServerConfig) {
	sc, chans, reqs, err := gossh.NewServerConn(nc, cfg)
	if err != nil {
		nc.Close()
		return
	}
	s.mu.Lock()
	s.conns = append(s.conns, sc)
	s.mu.Unlock()
	s.Accepted <- struct{}{}
	hangup := make(chan struct{})
	go func() {
		sc.Wait()
		close(hangup)
		s.Closed <- struct{}{}
	}()
	go func() {
		for r := range reqs {
			if r.WantReply {
				r.Reply(r.Type == "keepalive@openssh.com", nil)
			}
		}
	}()
	for ch := range chans {
		switch ch.ChannelType() {
		case "session":
			s.mu.Lock()
			mode := s.sessions
			s.mu.Unlock()
			switch mode {
			case "refuse":
				ch.Reject(gossh.ResourceShortage, "too many sessions")
			case "stall":
			default:
				go s.session(ch, hangup)
			}
		case "direct-tcpip":
			go s.direct(ch)
		default:
			ch.Reject(gossh.UnknownChannelType, "no")
		}
	}
}

func (s *Server) session(nch gossh.NewChannel, hangup <-chan struct{}) {
	ch, reqs, err := nch.Accept()
	if err != nil {
		return
	}
	defer ch.Close()
	for r := range reqs {
		if r.Type != "exec" {
			if r.WantReply {
				r.Reply(false, nil)
			}
			continue
		}
		var p struct{ Command string }
		if err := gossh.Unmarshal(r.Payload, &p); err != nil {
			r.Reply(false, nil)
			return
		}
		r.Reply(true, nil)
		s.mu.Lock()
		s.commands = append(s.commands, p.Command)
		run := s.exec
		s.mu.Unlock()
		if run == nil {
			run = func(cmd string, stdin io.Reader, stdout, stderr io.Writer) int {
				return s.shell(cmd, stdin, stdout, stderr, hangup)
			}
		}
		code := run(p.Command, ch, ch, ch.Stderr())
		ch.CloseWrite()
		ch.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{uint32(code)}))
		return
	}
}

func (s *Server) direct(nch gossh.NewChannel) {
	var p struct {
		Addr     string
		Port     uint32
		OrigAddr string
		OrigPort uint32
	}
	if err := gossh.Unmarshal(nch.ExtraData(), &p); err != nil {
		nch.Reject(gossh.ConnectionFailed, "bad request")
		return
	}
	addr := net.JoinHostPort(p.Addr, strconv.Itoa(int(p.Port)))
	s.mu.Lock()
	forward := s.forward
	s.mu.Unlock()
	if forward != nil {
		addr = forward(addr)
	}
	nc, err := net.Dial(netOf(addr), addr)
	if err != nil {
		nch.Reject(gossh.ConnectionFailed, err.Error())
		return
	}
	ch, reqs, err := nch.Accept()
	if err != nil {
		nc.Close()
		return
	}
	go gossh.DiscardRequests(reqs)
	go func() {
		io.Copy(nc, ch)
		if cw, ok := nc.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
	}()
	io.Copy(ch, nc)
	ch.Close()
	nc.Close()
}

func netOf(addr string) string {
	if strings.HasPrefix(addr, "/") {
		return "unix"
	}
	return "tcp"
}
