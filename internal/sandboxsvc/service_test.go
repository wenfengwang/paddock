// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

type report struct {
	execs, ptys int
	touch       bool
}

type holds struct {
	mu      sync.Mutex
	reports []report
	changed chan struct{}
	said    holdreport.Answer
	away    error
}

func (h *holds) say(a holdreport.Answer, away error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.said, h.away = a, away
}

func (h *holds) Report(execs, ptys int, touch bool) (holdreport.Answer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reports = append(h.reports, report{execs, ptys, touch})
	select {
	case h.changed <- struct{}{}:
	default:
	}
	return h.said, h.away
}

func (h *holds) waitFor(t *testing.T, what string, cond func([]report) bool) {
	t.Helper()
	deadline := time.After(time.Minute)
	for !cond(h.all()) {
		select {
		case <-h.changed:
		case <-deadline:
			t.Fatalf("no %s in the reports %v", what, h.all())
		}
	}
}

func (h *holds) all() []report {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]report(nil), h.reports...)
}

func (h *holds) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reports = nil
}

type fixture struct {
	svc   *Service
	c     svcv1.RuntimeClient
	ctx   context.Context
	dir   string
	holds *holds
	clk   *clock.Fake
}

func (f *fixture) advanceWhenPending(t *testing.T, d time.Duration) {
	t.Helper()
	waitUntil(t, func() bool { return f.clk.Pending() > 0 })
	f.clk.Advance(d)
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		runtime.Gosched()
	}
}

func start(t *testing.T) *fixture {
	return startAt(t, "")
}

func startAt(t *testing.T, root string) *fixture {
	t.Helper()
	return startWith(t, root, nil)
}

func startWith(t *testing.T, root string, configure func(*Config)) *fixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if root == "*" {
		root = dir
	}
	h := &holds{changed: make(chan struct{}, 1), said: holdreport.Answer{Env: map[string]string{}}}
	clk := clock.NewFake(time.Unix(1_700_000_000, 0))
	cfg := Config{Root: root, Workspace: dir, Holds: h, Clock: clk}
	if configure != nil {
		configure(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.Serve(ctx, ln, func(c string) error {
			if c != "secret" {
				return errors.New("not the secret")
			}
			return nil
		})
	}()
	cc, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cc.Close()
		cancel()
		<-done
	})
	return &fixture{svc: s, c: svcv1.NewRuntimeClient(cc), dir: dir, holds: h, clk: clk,
		ctx: metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer secret")}
}

func code(err error) codes.Code { return status.Code(err) }

func TestAuth(t *testing.T) {
	f := start(t)
	if _, err := f.c.ListPtys(context.Background(), &svcv1.ListPtysRequest{}); code(err) != codes.Unauthenticated {
		t.Fatalf("no token: %v", err)
	}
	bad := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer nope")
	if _, err := f.c.ListPtys(bad, &svcv1.ListPtysRequest{}); code(err) != codes.Unauthenticated {
		t.Fatalf("bad token: %v", err)
	}
	if _, err := f.c.Wake(f.ctx, &svcv1.WakeRequest{}); code(err) != codes.Unimplemented {
		t.Fatalf("a lifecycle RPC: %v", err)
	}
}

func TestFiles(t *testing.T) {
	f := start(t)
	p := filepath.Join(f.dir, "sub", "a.txt")
	w, err := f.c.WriteFile(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Header{Header: &svcv1.WriteFileHeader{Path: p}}})
	big := strings.Repeat("x", 200<<10)
	for _, part := range []string{"hello ", big} {
		w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Data{Data: []byte(part)}})
	}
	if _, err := w.CloseAndRecv(); err != nil {
		t.Fatal(err)
	}
	r, err := f.c.ReadFile(f.ctx, &svcv1.ReadFileRequest{Path: p})
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	var entry *svcv1.FileEntry
	for {
		c, err := r.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if entry == nil {
			entry = c.GetEntry()
		}
		got = append(got, c.GetData()...)
	}
	if string(got) != "hello "+big || entry.GetType() != "file" || entry.GetSize() != int64(len(got)) || entry.GetPath() != p {
		t.Fatalf("read %d bytes, entry %v", len(got), entry)
	}
	os.Symlink("a.txt", filepath.Join(f.dir, "sub", "l"))
	list, err := f.c.ListEntries(f.ctx, &svcv1.ListEntriesRequest{Path: f.dir, Depth: 2})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range list.GetEntries() {
		names = append(names, e.GetName()+":"+e.GetType())
	}
	if strings.Join(names, ",") != "sub:directory,a.txt:file,l:symlink" || list.GetEntries()[2].GetTarget() != "a.txt" {
		t.Fatalf("list %v", names)
	}
	if _, err := f.c.DeletePath(f.ctx, &svcv1.DeletePathRequest{Path: filepath.Join(f.dir, "sub")}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.ListEntries(f.ctx, &svcv1.ListEntriesRequest{Path: filepath.Join(f.dir, "sub")}); code(err) != codes.NotFound {
		t.Fatalf("list of a deleted directory: %v", err)
	}
	if _, err := f.c.ListEntries(f.ctx, &svcv1.ListEntriesRequest{Path: "relative"}); code(err) != codes.InvalidArgument {
		t.Fatalf("a relative path: %v", err)
	}
	for _, r := range f.holds.all() {
		if !r.touch || r.execs != 0 || r.ptys != 0 {
			t.Fatalf("file reports %v", f.holds.all())
		}
	}
	if len(f.holds.all()) < 5 {
		t.Fatalf("file reports %v", f.holds.all())
	}
}

func execAll(t *testing.T, f *fixture, r *svcv1.ExecRequest) (stdout, stderr string, exit *svcv1.ExecExit, err error) {
	t.Helper()
	s, err := f.c.Exec(f.ctx, r)
	if err != nil {
		return "", "", nil, err
	}
	for {
		fr, err := s.Recv()
		if errors.Is(err, io.EOF) {
			return stdout, stderr, exit, nil
		}
		if err != nil {
			return stdout, stderr, exit, err
		}
		switch x := fr.GetFrame().(type) {
		case *svcv1.ExecFrame_Stdout:
			stdout += x.Stdout
		case *svcv1.ExecFrame_Stderr:
			stderr += x.Stderr
		case *svcv1.ExecFrame_Exit:
			exit = x.Exit
		}
	}
}

func TestExec(t *testing.T) {
	f := start(t)
	os.Mkdir(filepath.Join(f.dir, "w"), 0o755)
	out, errOut, exit, err := execAll(t, f, &svcv1.ExecRequest{
		Command: []string{"sh", "-c", `pwd; echo "$GREETING"; cat; printf '\377' ; echo oops >&2; exit 3`},
		Cwd:     proto.String("w"), Env: map[string]string{"GREETING": "hi"}, Stdin: proto.String("from stdin\n")})
	if err != nil {
		t.Fatal(err)
	}
	if out != filepath.Join(f.dir, "w")+"\nhi\nfrom stdin\n�" || errOut != "oops\n" || exit.GetExitCode() != 3 || exit.Signal != nil {
		t.Fatalf("stdout %q, stderr %q, exit %v", out, errOut, exit)
	}
	if want := []report{{1, 0, false}, {0, 0, false}}; len(f.holds.all()) != 2 || f.holds.all()[0] != want[0] || f.holds.all()[1] != want[1] {
		t.Fatalf("reports %v", f.holds.all())
	}
	timedOut := make(chan *svcv1.ExecExit, 1)
	go func() {
		_, _, exit, err := execAll(t, f, &svcv1.ExecRequest{Command: []string{"sleep", "30"}, TimeoutSeconds: proto.Int32(1)})
		if err != nil {
			t.Error(err)
		}
		timedOut <- exit
	}()
	f.advanceWhenPending(t, time.Second)
	if exit := <-timedOut; exit.GetSignal() != "SIGKILL" || exit.ExitCode != nil || exit.GetDurationMs() != 1000 {
		t.Fatalf("timeout: %v", exit)
	}
	if _, _, _, err := execAll(t, f, &svcv1.ExecRequest{Command: []string{"no-such-command-x"}}); code(err) != codes.NotFound {
		t.Fatalf("missing command: %v", err)
	}
	if _, _, _, err := execAll(t, f, &svcv1.ExecRequest{Command: []string{"true"}, TimeoutSeconds: proto.Int32(3601)}); code(err) != codes.InvalidArgument {
		t.Fatalf("too long a timeout: %v", err)
	}
	if _, _, _, err := execAll(t, f, &svcv1.ExecRequest{}); code(err) != codes.InvalidArgument {
		t.Fatalf("no command: %v", err)
	}
}

func TestACommandHasTheSecretsThatTheDaemonSays(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("terminals need Linux")
	}
	hosts := []secretenv.Host{{Host: "git.example.com", Header: "Authorization", Auth: "basic", Username: "bot"}}
	answer := func(value string) holdreport.Answer {
		s := secretenv.Secrets{Secrets: []secretenv.Secret{{Name: "TOKEN", Value: value, Hosts: hosts}}}
		return holdreport.Answer{Env: s.Env("/bin/paddockd")}
	}
	const git = "\n\n!'/bin/paddockd' git-credential --host 'git.example.com' --username 'bot' --secret TOKEN\n"
	command := []string{"sh", "-c", `[ "$TOKEN" ] || echo no token >&2; echo "$TOKEN$MINE"; echo x >> ran
		git --no-pager config --get-all credential.https://git.example.com.helper`}
	mine := map[string]string{"MINE": "+mine"}
	for name, run := range map[string]func(f *fixture, id string) (string, error){
		"an exec": func(f *fixture, _ string) (string, error) {
			out, errOut, _, err := execAll(t, f, &svcv1.ExecRequest{Command: command, Env: mine})
			return errOut + out, err
		},
		"a terminal": func(f *fixture, id string) (string, error) {
			var headers metadata.MD
			_, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: id, Command: command, Env: mine}, grpc.Header(&headers))
			if err != nil {
				if len(headers) > 0 { // the runtime asks again only before the headers
					t.Errorf("the headers %v come before %v", headers, err)
				}
				return "", err
			}
			a, err := f.c.AttachPty(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{Id: id}}})
			out, _ := readUntil(t, a, "never printed")
			return strings.ReplaceAll(out, "\r\n", "\n"), nil
		},
	} {
		f, ran := startAt(t, "*"), 0
		put(t, filepath.Join(f.dir, secretenv.File), `{"secrets":[{"name":"TOKEN","value":"what only root can read"}]}`, 0)
		never := "paddock: the agent's daemon does not run, so this program has none of the agent's secrets. The files in " +
			filepath.Join(f.dir, "var/lib/paddock/log") + " say why.\nno token\n+mine\n"
		for _, c := range []struct {
			what  string
			after time.Duration
			said  holdreport.Answer
			away  error
			code  codes.Code
			text  string
		}{
			{"a secret", 0, answer("one"), nil, codes.OK, "one+mine" + git},
			{"a changed secret, and then the daemon went away", 0, answer("two"), errors.New("away"), codes.OK, "two+mine" + git},
			{"no file that the daemon can read", 0, holdreport.Answer{Error: "why not"}, nil, codes.Internal, "why not"},
			{"a daemon that starts long after the service", time.Hour, holdreport.Answer{}, errors.New("away"), codes.Unavailable, "the daemon, which has"},
			{"no answer for almost ten seconds", 10*time.Second - 1, holdreport.Answer{}, errors.New("away"), codes.Unavailable, "the daemon, which has"},
			{"an answer at last", 0, answer("three"), nil, codes.OK, "three+mine" + git},
			{"no answer for ten seconds", 1, holdreport.Answer{}, errors.New("away"), codes.OK, never},
			{"an answer after that", 0, answer("four"), nil, codes.OK, "four+mine" + git},
		} {
			f.holds.say(c.said, c.away)
			f.clk.Advance(c.after)
			out, err := run(f, fmt.Sprint("t", ran))
			if c.code == codes.OK {
				ran++
			}
			if code(err) != c.code || err == nil && out != c.text || err != nil && !strings.Contains(err.Error(), c.text) {
				t.Errorf("%s, %s: %q, %v", name, c.what, out, err)
			}
			if b, _ := os.ReadFile(filepath.Join(f.dir, "ran")); len(b) != 2*ran {
				t.Errorf("%s, %s: %d programs have run, want %d", name, c.what, len(b)/2, ran)
			}
			if rs := f.holds.all(); rs[len(rs)-1].execs+rs[len(rs)-1].ptys > 0 {
				t.Errorf("%s, %s: the hold stays", name, c.what)
			}
		}
	}
}

func alive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	return err == nil && !strings.Contains(string(b), ") Z ")
}

// left answers the process that a command has put in the background and written to pid, once it is in a group of its own.
func left(t *testing.T, f *fixture) int {
	t.Helper()
	var pid int
	waitUntil(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(f.dir, "pid"))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		group, err := syscall.Getpgid(max(pid, 1))
		return pid > 0 && (err != nil || group == pid)
	})
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func TestWhatACommandLeavesInTheBackground(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("setsid is Linux's")
	}
	background := "setsid sleep 60 & echo $! > pid; echo started"
	t.Run("the command ends", func(t *testing.T) {
		f := start(t)
		out, _, exit, err := execAll(t, f, &svcv1.ExecRequest{Command: []string{"sh", "-c", background}})
		if err != nil || out != "started\n" || exit.GetExitCode() != 0 || exit.Signal != nil {
			t.Errorf("printed %q, exit %v, %v", out, exit, err)
		}
		if pid := left(t, f); !alive(pid) {
			t.Error("what the command left in the background is dead")
		}
	})
	t.Run("the command runs too long", func(t *testing.T) {
		f := start(t)
		ended := make(chan *svcv1.ExecExit, 1)
		go func() {
			_, _, exit, err := execAll(t, f, &svcv1.ExecRequest{Command: []string{"sh", "-c", background + "; sleep 60"}, TimeoutSeconds: proto.Int32(1)})
			if err != nil {
				t.Error(err)
			}
			ended <- exit
		}()
		pid := left(t, f)
		f.advanceWhenPending(t, time.Second)
		if exit := <-ended; exit.GetSignal() != "SIGKILL" {
			t.Errorf("exit %v", exit)
		}
		waitUntil(t, func() bool { return !alive(pid) })
	})
	t.Run("the client goes", func(t *testing.T) {
		f := start(t)
		ctx, cancel := context.WithCancel(f.ctx)
		if _, err := f.c.Exec(ctx, &svcv1.ExecRequest{Command: []string{"sh", "-c", background + "; sleep 60"}}); err != nil {
			t.Fatal(err)
		}
		pid := left(t, f)
		cancel()
		f.holds.waitFor(t, "end of the hold", func(rs []report) bool { return len(rs) > 1 && rs[len(rs)-1].execs == 0 })
		waitUntil(t, func() bool { return !alive(pid) })
	})
}

func TestExecAbsoluteCwd(t *testing.T) {
	pwd := func(t *testing.T, f *fixture, cwd string) (string, error) {
		t.Helper()
		out, _, _, err := execAll(t, f, &svcv1.ExecRequest{Command: []string{"pwd"}, Cwd: proto.String(cwd)})
		return strings.TrimSpace(out), err
	}
	t.Run("local", func(t *testing.T) {
		f := startAt(t, "*")
		repo := filepath.Join(f.dir, "repo")
		os.Mkdir(repo, 0o755)
		printed, _, _, err := execAll(t, f, &svcv1.ExecRequest{Command: []string{"sh", "-c", "cd repo && pwd"}})
		if err != nil || strings.TrimSpace(printed) != repo {
			t.Fatalf("printed %q, err %v", printed, err)
		}
		for _, cwd := range []string{strings.TrimSpace(printed), "/repo", f.dir + "/repo/../repo"} {
			if got, err := pwd(t, f, cwd); err != nil || got != repo {
				t.Errorf("cwd %q: ran in %q, err %v", cwd, got, err)
			}
		}
		if got, err := pwd(t, f, f.dir); err != nil || got != f.dir {
			t.Errorf("cwd the root: ran in %q, err %v", got, err)
		}
		if _, err := pwd(t, f, filepath.Dir(f.dir)); code(err) != codes.FailedPrecondition {
			t.Errorf("cwd outside the root: %v", err)
		}
	})
	t.Run("machine", func(t *testing.T) {
		f := startAt(t, "")
		repo := filepath.Join(f.dir, "repo")
		os.Mkdir(repo, 0o755)
		if got, err := pwd(t, f, repo); err != nil || got != repo {
			t.Errorf("cwd %q: ran in %q, err %v", repo, got, err)
		}
		if _, err := pwd(t, f, "/repo"); code(err) != codes.FailedPrecondition {
			t.Errorf("cwd /repo: %v", err)
		}
	})
}

func TestValidPrefix(t *testing.T) {
	e := []byte("a€")
	for i, want := range []int{0, 1, 1, 1, 4} {
		if got := validPrefix(e[:i]); got != want {
			t.Fatalf("validPrefix(%q) = %d, want %d", e[:i], got, want)
		}
	}
}

func readUntil(t *testing.T, s svcv1.Runtime_AttachPtyClient, want string) (string, *svcv1.PtyExit) {
	t.Helper()
	var got string
	for !strings.Contains(got, want) {
		o, err := s.Recv()
		if err != nil {
			t.Fatalf("read %q waiting for %q: %v", got, want, err)
		}
		if x := o.GetExit(); x != nil {
			return got, x
		}
		got += string(o.GetData())
	}
	return got, nil
}

func TestLoginShell(t *testing.T) {
	dir := t.TempDir()
	runnable := filepath.Join(dir, "runnable")
	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(runnable, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fallback := []string{"/bin/sh", "-l"}
	for _, c := range []struct {
		name  string
		shell string
		want  []string
	}{
		{"the passwd shell", runnable, []string{runnable, "-l"}},
		{"no passwd entry, or an empty shell", "", fallback},
		{"a relative shell", "bash", fallback},
		{"usr sbin nologin", "/usr/sbin/nologin", fallback},
		{"sbin nologin", "/sbin/nologin", fallback},
		{"bin false", "/bin/false", fallback},
		{"usr bin false", "/usr/bin/false", fallback},
		{"a missing shell", filepath.Join(dir, "missing"), fallback},
		{"a shell that is not executable", plain, fallback},
		{"a directory", dir, fallback},
	} {
		if got := loginShell(c.shell); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPty(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("terminals need Linux")
	}
	f := start(t)
	open := &svcv1.OpenPtyRequest{Id: "t1", Command: []string{"sh"}, Cols: 100, Rows: 30, Env: map[string]string{"PS1": "$ "}}
	p, err := f.c.OpenPty(f.ctx, open)
	if err != nil {
		t.Fatal(err)
	}
	if p.GetState() != "running" || p.GetCwd() != f.dir || p.GetCols() != 100 {
		t.Fatalf("pty %v", p)
	}
	if again, err := f.c.OpenPty(f.ctx, open); err != nil || !again.GetCreatedAt().AsTime().Equal(p.GetCreatedAt().AsTime()) {
		t.Fatalf("the same open again: %v %v", again, err)
	}
	other := proto.Clone(open).(*svcv1.OpenPtyRequest)
	other.Rows = 10
	if _, err := f.c.OpenPty(f.ctx, other); code(err) != codes.AlreadyExists {
		t.Fatalf("another open with the id: %v", err)
	}
	unsized := &svcv1.OpenPtyRequest{Id: "unsized", Command: []string{"sh"}}
	if d, err := f.c.OpenPty(f.ctx, unsized); err != nil || d.GetCols() != 80 || d.GetRows() != 24 {
		t.Fatalf("an open without a size: %v %v", d, err)
	}
	sized := proto.Clone(unsized).(*svcv1.OpenPtyRequest)
	sized.Cols, sized.Rows = 80, 24
	if _, err := f.c.OpenPty(f.ctx, sized); err != nil {
		t.Fatalf("an open with the default size: %v", err)
	}
	if _, err := f.c.OpenPty(f.ctx, unsized); err != nil {
		t.Fatalf("an open without a size again: %v", err)
	}
	if _, err := f.c.ClosePty(f.ctx, &svcv1.ClosePtyRequest{Id: "unsized"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: "bad id"}); code(err) != codes.InvalidArgument {
		t.Fatalf("a bad id: %v", err)
	}
	login, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: "login", Env: map[string]string{"HOME": t.TempDir()}})
	if want := defaultShell(); err != nil || !slices.Equal(login.GetCommand(), want) {
		t.Fatalf("the default command is not the login shell %v: %v %v", want, login, err)
	}
	l, err := f.c.AttachPty(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	l.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{Id: "login"}}})
	l.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte("echo login-$((2+2))\n")}})
	readUntil(t, l, "login-4")
	l.CloseSend()
	if _, err := f.c.ClosePty(f.ctx, &svcv1.ClosePtyRequest{Id: "login"}); err != nil {
		t.Fatal(err)
	}

	f.holds.reset()
	a, err := f.c.AttachPty(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{Id: "t1"}}})
	a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte("echo one-$((1+1))\n")}})
	readUntil(t, a, "one-2")
	if g, _ := f.c.GetPty(f.ctx, &svcv1.GetPtyRequest{Id: "t1"}); g.GetAttached() != 1 {
		t.Fatalf("attached %d", g.GetAttached())
	}
	a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Resize{Resize: &svcv1.PtyResize{Cols: 120, Rows: 40}}})
	a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte("stty size\n")}})
	readUntil(t, a, "40 120")
	a.CloseSend()

	b, err := f.c.AttachPty(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	b.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{Id: "t1"}}})
	readUntil(t, b, "one-2")
	waitUntil(t, func() bool {
		g, _ := f.c.GetPty(f.ctx, &svcv1.GetPtyRequest{Id: "t1"})
		return g.GetAttached() == 1
	})
	b.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte("exit 7\n")}})
	_, exit := readUntil(t, b, "never printed")
	if exit.GetExitCode() != 7 {
		t.Fatalf("exit %v", exit)
	}
	g, _ := f.c.GetPty(f.ctx, &svcv1.GetPtyRequest{Id: "t1"})
	if g.GetState() != "exited" || g.GetExitCode() != 7 || g.GetAttached() != 0 {
		t.Fatalf("exited pty %v", g)
	}
	var attached, touched bool
	for _, r := range f.holds.all() {
		attached = attached || r.ptys == 1
		touched = touched || r.touch
	}
	if last := f.holds.all()[len(f.holds.all())-1]; !attached || !touched || last.ptys != 0 {
		t.Fatalf("reports %v", f.holds.all())
	}

	if _, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: "t2", Command: []string{"sleep", "60"}}); err != nil {
		t.Fatal(err)
	}
	if l, _ := f.c.ListPtys(f.ctx, &svcv1.ListPtysRequest{}); len(l.GetPtys()) != 2 || l.GetPtys()[1].GetId() != "t2" {
		t.Fatalf("list %v", l)
	}
	if _, err := f.c.ClosePty(f.ctx, &svcv1.ClosePtyRequest{Id: "t2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.GetPty(f.ctx, &svcv1.GetPtyRequest{Id: "t2"}); code(err) != codes.NotFound {
		t.Fatalf("a closed pty: %v", err)
	}
}

func TestTerminalsAreLookedAtWhileOthersClose(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("terminals need Linux")
	}
	f := start(t)
	if _, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: "t1", Command: []string{"sh"}}); err != nil {
		t.Fatal(err)
	}
	const times = 20_000
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range times {
				if _, err := f.svc.GetPty(f.ctx, &svcv1.GetPtyRequest{Id: "t1"}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for range times {
		f.svc.ClosePty(f.ctx, &svcv1.ClosePtyRequest{Id: "none"})
	}
	wg.Wait()
}

func TestPtyForeground(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("terminals need Linux")
	}
	f := start(t)
	if _, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: "fg", Command: []string{"sh", "-i"}, Env: map[string]string{"PS1": "$ "}}); err != nil {
		t.Fatal(err)
	}
	defer f.c.ClosePty(f.ctx, &svcv1.ClosePtyRequest{Id: "fg"})
	a, err := f.c.AttachPty(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.CloseSend()
	a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{Id: "fg"}}})
	a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte("echo ready-$((1+1))\n")}})
	readUntil(t, a, "ready-2")
	foreground := func() *svcv1.PtyProcess {
		g, err := f.c.GetPty(f.ctx, &svcv1.GetPtyRequest{Id: "fg"})
		if err != nil {
			t.Fatal(err)
		}
		return g.GetForeground()
	}
	waitUntil(t, func() bool { return foreground() == nil })

	a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte("sleep 30\n")}})
	waitUntil(t, func() bool { return foreground().GetName() == "sleep" })
	fg := foreground()
	if l, _ := f.c.ListPtys(f.ctx, &svcv1.ListPtysRequest{}); l.GetPtys()[0].GetForeground().GetPid() != fg.GetPid() || fg.GetPid() <= 0 {
		t.Fatalf("listed %v, got %v", l, fg)
	}
	f.holds.reset()
	foreground()
	if rs := f.holds.all(); len(rs) != 0 {
		t.Fatalf("getting a pty reported %v", rs)
	}

	a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte{3}}})
	waitUntil(t, func() bool { return foreground() == nil })
}

func TestWhatATerminalLeavesInTheBackground(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("terminals need Linux")
	}
	open := func(t *testing.T) (*fixture, svcv1.Runtime_AttachPtyClient) {
		f := start(t)
		if _, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: "t", Command: []string{"sh", "-i"}, Env: map[string]string{"PS1": "$ "}}); err != nil {
			t.Fatal(err)
		}
		a, err := f.c.AttachPty(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{Id: "t"}}})
		return f, a
	}
	loop := "(for i in $(seq 6000); do echo tick; sleep 0.01; done) & echo $! > pid"
	t.Run("the shell ends", func(t *testing.T) {
		f, a := open(t)
		a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte("sleep 60 & echo $! > pid; echo last-$((1+1)); exit 7\n")}})
		out, exit := readUntil(t, a, "never printed")
		if exit.GetExitCode() != 7 || !strings.Contains(out, "last-2") {
			t.Errorf("exit %v after %q", exit, out)
		}
		if g, _ := f.c.GetPty(f.ctx, &svcv1.GetPtyRequest{Id: "t"}); g.GetState() != "exited" || g.GetExitCode() != 7 {
			t.Errorf("the terminal %v", g)
		}
		if pid := left(t, f); !alive(pid) {
			t.Error("what the shell left in the background is dead")
		}
	})
	t.Run("the shell ends and a loop prints on", func(t *testing.T) {
		f, a := open(t)
		a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte(loop + "; exit\n")}})
		left(t, f)
		if _, exit := readUntil(t, a, "never printed"); exit == nil || exit.GetExitCode() != 0 {
			t.Errorf("exit %v", exit)
		}
	})
	t.Run("a client closes it", func(t *testing.T) {
		f, a := open(t)
		a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte(loop + "\n")}})
		pid := left(t, f)
		if _, err := f.c.ClosePty(f.ctx, &svcv1.ClosePtyRequest{Id: "t"}); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, func() bool { return !alive(pid) })
		if _, exit := readUntil(t, a, "never printed"); exit == nil || exit.ExitCode != nil {
			t.Errorf("exit %v", exit)
		}
		f.holds.waitFor(t, "end of the hold", func(rs []report) bool { return rs[len(rs)-1].ptys == 0 })
	})
}

func TestAClientThatFallsBehindIsTold(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("terminals need Linux")
	}
	f := start(t)
	print := "echo ready; read x; head -c 16000000 /dev/zero | tr '\\0' x; echo last; touch printed; sleep 60"
	if _, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: "t", Command: []string{"sh", "-c", print}}); err != nil {
		t.Fatal(err)
	}
	attach := func() svcv1.Runtime_AttachPtyClient {
		a, err := f.c.AttachPty(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{Id: "t"}}})
		return a
	}
	slow := attach()
	readUntil(t, slow, "ready")
	slow.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte("\n")}})
	waitUntil(t, func() bool { _, err := os.Stat(filepath.Join(f.dir, "printed")); return err == nil })
	var err error
	for err == nil {
		_, err = slow.Recv()
	}
	if code(err) != codes.ResourceExhausted {
		t.Errorf("a client that did not read for 16 MB: %v", err)
	}
	if again, _ := readUntil(t, attach(), "last"); len(again) != scrollback {
		t.Errorf("it comes back to %d bytes, want %d", len(again), scrollback)
	}
}

func TestPtyOutputHoldsWithNoClient(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("terminals need Linux")
	}
	f := start(t)
	if _, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: "build", Command: []string{"sh", "-c", "while :; do echo tick; sleep 0.01; done"}}); err != nil {
		t.Fatal(err)
	}
	defer f.c.ClosePty(f.ctx, &svcv1.ClosePtyRequest{Id: "build"})
	f.holds.reset()
	f.clk.Advance(touchEvery)
	f.holds.waitFor(t, "touch from the output", func(rs []report) bool {
		return len(rs) > 0 && rs[0] == report{0, 0, true}
	})
}

func TestIdleWaitsForCommandsAndTerminals(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("terminals need Linux")
	}
	f := start(t)
	until := func(name string) []string {
		return []string{"sh", "-c", "until [ -e " + name + " ]; do sleep 0.02; done"}
	}
	create := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(f.dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	idle := make(chan struct{})
	wait := func(why string) {
		t.Helper()
		select {
		case <-idle:
			t.Fatalf("idle %s", why)
		case <-time.After(1500 * time.Millisecond):
		}
	}
	ended := make(chan error, 1)
	go func() {
		_, _, _, err := execAll(t, f, &svcv1.ExecRequest{Command: until("command")})
		ended <- err
	}()
	f.holds.waitFor(t, "hold of the command", func(rs []report) bool { return len(rs) > 0 && rs[len(rs)-1].execs == 1 })
	go func() {
		f.svc.Idle()
		close(idle)
	}()
	wait("while a command runs")
	if _, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: "nobody-attached", Command: until("terminal")}); err != nil {
		t.Fatal(err)
	}
	create("command")
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	wait("while a terminal runs that no client is attached to")
	create("terminal")
	select {
	case <-idle:
	case <-time.After(time.Minute):
		t.Fatal("not idle with nothing running")
	}
}

func TestWatch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("file watch needs Linux")
	}
	f := startWith(t, "", func(c *Config) { c.Clock = clock.Real() })
	ctx, cancel := context.WithTimeout(f.ctx, time.Minute)
	defer cancel()
	w, err := f.c.Watch(ctx, &svcv1.WatchRequest{Path: f.dir})
	if err != nil {
		t.Fatal(err)
	}
	if fr, err := w.Recv(); err != nil || fr.GetResync() == nil {
		t.Fatalf("first frame %v %v", fr, err)
	}
	expect := func(op error, want string) {
		t.Helper()
		if op != nil {
			t.Fatal(op)
		}
		for {
			fr, err := w.Recv()
			if err != nil || fr.GetChange() == nil {
				t.Fatalf("waiting for %q: %v, %v", want, fr, err)
			}
			c := fr.GetChange()
			got := strings.TrimPrefix(c.GetPath(), f.dir+"/") + " " + c.GetKind()
			if c.To != nil {
				got += " " + strings.TrimPrefix(c.GetTo(), f.dir+"/")
			}
			if got == want {
				return
			}
			if c.GetKind() != "modified" {
				t.Fatalf("got %q, want %q", got, want)
			}
		}
	}
	a, d := filepath.Join(f.dir, "a"), filepath.Join(f.dir, "d")
	b := filepath.Join(d, "b")
	expect(os.WriteFile(a, []byte("1"), 0o644), "a created")
	expect(os.WriteFile(a, []byte("2"), 0o644), "a modified")
	expect(os.Mkdir(d, 0o755), "d created")
	expect(os.WriteFile(filepath.Join(d, "ready"), nil, 0o644), "d/ready created")
	expect(os.Rename(a, b), "a moved d/b")
	expect(os.Remove(b), "d/b deleted")
	if len(f.holds.all()) != 0 {
		t.Fatalf("a watch reported holds: %v", f.holds.all())
	}
	s, err := f.c.Watch(f.ctx, &svcv1.WatchRequest{Path: filepath.Join(f.dir, "none")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recv(); code(err) != codes.NotFound {
		t.Fatalf("watch of a missing path: %v", err)
	}
}

func TestAbsolutePathsAreUnderTheRoot(t *testing.T) {
	f := startAt(t, "*")
	if err := os.MkdirAll(filepath.Join(f.dir, "srv", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, _, _, err := execAll(t, f, &svcv1.ExecRequest{Command: []string{"pwd"}, Cwd: proto.String("/srv/app")})
	if err != nil || out != filepath.Join(f.dir, "srv", "app")+"\n" {
		t.Fatalf("pwd at /srv/app = %q, %v", out, err)
	}
	l, err := f.c.ListEntries(f.ctx, &svcv1.ListEntriesRequest{Path: "/srv"})
	if err != nil || len(l.GetEntries()) != 1 || l.GetEntries()[0].GetPath() != "/srv/app" {
		t.Fatalf("list of /srv = %v, %v", l, err)
	}
	if runtime.GOOS != "linux" {
		return
	}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	w, err := f.c.Watch(ctx, &svcv1.WatchRequest{Path: "/srv"})
	if err != nil {
		t.Fatal(err)
	}
	if fr, err := w.Recv(); err != nil || fr.GetResync() == nil {
		t.Fatalf("first frame %v %v", fr, err)
	}
	got := make(chan *svcv1.WatchChange, 1)
	go func() {
		fr, err := w.Recv()
		if err == nil {
			got <- fr.GetChange()
		}
	}()
	os.WriteFile(filepath.Join(f.dir, "srv", "app", "x"), []byte("1"), 0o644)
	select {
	case c := <-got:
		if c.GetPath() != "/srv/app/x" || c.GetKind() != "created" {
			t.Fatalf("change %v", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no change")
	}
}

func TestHostPathsUnderTheRoot(t *testing.T) {
	f := startAt(t, "*")
	host := filepath.Join(f.dir, "srv")
	if err := os.MkdirAll(host, 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := f.c.WriteFile(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Header{Header: &svcv1.WriteFileHeader{Path: filepath.Join(host, "h.txt")}}})
	w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Data{Data: []byte("hi")}})
	if _, err := w.CloseAndRecv(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(host, "h.txt")); err != nil || string(b) != "hi" {
		t.Fatalf("written at %q: %q, %v", host, b, err)
	}
	for _, p := range []string{"/srv/h.txt", filepath.Join(host, "h.txt")} {
		r, err := f.c.ReadFile(f.ctx, &svcv1.ReadFileRequest{Path: p})
		if err != nil {
			t.Fatal(err)
		}
		c, err := r.Recv()
		if err != nil || string(c.GetData()) != "hi" || c.GetEntry().GetPath() != "/srv/h.txt" {
			t.Fatalf("read %q: %v, %v", p, c, err)
		}
	}
	l, err := f.c.ListEntries(f.ctx, &svcv1.ListEntriesRequest{Path: host})
	if err != nil || len(l.GetEntries()) != 1 || l.GetEntries()[0].GetPath() != "/srv/h.txt" {
		t.Fatalf("list of %q = %v, %v", host, l, err)
	}
	if _, err := f.c.DeletePath(f.ctx, &svcv1.DeletePathRequest{Path: filepath.Join(host, "h.txt")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(host, "h.txt")); !os.IsNotExist(err) {
		t.Fatalf("after delete: %v", err)
	}
	if runtime.GOOS != "linux" {
		return
	}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	ws, err := f.c.Watch(ctx, &svcv1.WatchRequest{Path: host})
	if err != nil {
		t.Fatal(err)
	}
	if fr, err := ws.Recv(); err != nil || fr.GetResync() == nil {
		t.Fatalf("first frame %v %v", fr, err)
	}
	got := make(chan *svcv1.WatchChange, 1)
	go func() {
		fr, err := ws.Recv()
		if err == nil {
			got <- fr.GetChange()
		}
	}()
	os.WriteFile(filepath.Join(host, "y"), []byte("1"), 0o644)
	select {
	case c := <-got:
		if c.GetPath() != "/srv/y" || c.GetKind() != "created" {
			t.Fatalf("change %v", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no change")
	}
}

func TestHeadersBeforeTheOperation(t *testing.T) {
	f := start(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	s, err := f.c.Exec(ctx, &svcv1.ExecRequest{Command: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	headers := make(chan error, 1)
	go func() {
		_, err := s.Header()
		headers <- err
	}()
	select {
	case err := <-headers:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("no headers while a silent command runs")
	}
	if r := f.holds.all(); len(r) == 0 || r[0].execs != 1 {
		t.Fatalf("headers before the hold: %v", r)
	}
}

func TestLimits(t *testing.T) {
	f := start(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	for i := range maxExecs {
		s, err := f.c.Exec(ctx, &svcv1.ExecRequest{Command: []string{"sleep", "30"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Header(); err != nil {
			t.Fatalf("exec %d: %v", i, err)
		}
	}
	if _, _, _, err := execAll(t, f, &svcv1.ExecRequest{Command: []string{"true"}}); code(err) != codes.ResourceExhausted {
		t.Fatalf("exec past the limit: %v", err)
	}
	if runtime.GOOS != "linux" {
		return
	}
	for i := range maxPtys {
		if _, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: fmt.Sprintf("p%d", i), Command: []string{"sleep", "30"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.c.OpenPty(f.ctx, &svcv1.OpenPtyRequest{Id: "over", Command: []string{"sleep", "30"}}); code(err) != codes.ResourceExhausted {
		t.Fatalf("a PTY past the limit: %v", err)
	}
	for i := range maxAttached {
		a, err := f.c.AttachPty(ctx)
		if err != nil {
			t.Fatal(err)
		}
		a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{Id: "p0"}}})
		if _, err := a.Header(); err != nil {
			t.Fatalf("attach %d: %v", i, err)
		}
	}
	a, err := f.c.AttachPty(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{Id: "p0"}}})
	if _, err := a.Recv(); code(err) != codes.ResourceExhausted {
		t.Fatalf("an attach past the limit: %v", err)
	}
	for range maxWatches {
		w, err := f.c.Watch(ctx, &svcv1.WatchRequest{Path: f.dir})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Recv(); err != nil {
			t.Fatal(err)
		}
	}
	w, err := f.c.Watch(ctx, &svcv1.WatchRequest{Path: f.dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Recv(); code(err) != codes.ResourceExhausted {
		t.Fatalf("a watch past the limit: %v", err)
	}
}
