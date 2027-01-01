// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	"github.com/wenfengwang/paddock/internal/daemon/link"
	"github.com/wenfengwang/paddock/internal/proctree"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const childEnv = "PADDOCK_DIRECTORY_CHILD"

type child struct {
	Root, Gateway, Hook, KillAt string
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == HookCommand {
		os.Exit(RunHook(os.Args[2:], os.Stdin, os.Stderr))
	}
	if v := os.Getenv(childEnv); v != "" {
		var c child
		if err := json.Unmarshal([]byte(v), &c); err != nil {
			panic(err)
		}
		runChild(c)
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GIT_") {
			os.Unsetenv(k)
		}
	}
	home, err := os.MkdirTemp("", "home")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func runChild(c child) {
	conn, err := grpc.NewClient("unix:"+c.Gateway, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		panic(err)
	}
	var mu sync.Mutex
	steps := map[string]int{}
	run(context.Background(), c.Root, c.Hook, linkv1.NewDaemonGatewayClient(conn), slog.New(slog.NewTextHandler(os.Stderr, nil)), nil, func(step string) {
		mu.Lock()
		defer mu.Unlock()
		steps[step]++
		if fmt.Sprintf("%s/%d", step, steps[step]) == c.KillAt {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}, Host{Use: func(u *InUse) { fmt.Fprintln(os.Stderr, "in use:", u.Live.Commit) }, Failed: func(*linkv1.AgentLive, error) {}, Decided: func() {}}, func(*Directory) {})
}

func sandboxUser(root string) *account.User {
	if os.Geteuid() != 0 {
		return account.Current()
	}
	return &account.User{UID: 65534, GID: 65534, Name: "nobody", Home: filepath.Join(root, "home/user"), Switch: true}
}

func run(ctx context.Context, root, hook string, gw linkv1.DaemonGatewayClient, log *slog.Logger, fns Functions, step func(string), h Host, started func(*Directory)) {
	client := link.New(link.Config{Client: gw, Log: log, Hello: &linkv1.Hello{AgentId: "agt_1", InstanceId: fmt.Sprint("dmn_", time.Now().UnixNano())}})
	dir := filepath.Join(root, "var/lib/paddock/agent")
	d := New(Options{
		AgentID: "agt_1", Copy: filepath.Join(root, "home/user/.paddock"), Dir: dir, Hook: hook,
		User: sandboxUser(root), Gateway: gw, Functions: fns, Log: log, step: step,
	})
	started(d)
	var wg sync.WaitGroup
	h.Connected = func() bool { step("looks"); return client.Connected() }
	wg.Go(func() { d.Run(ctx, h) })
	client.Run(ctx, func(in link.Inbound) {
		switch x := in.(type) {
		case link.Welcome:
			d.Live(x.Welcome.GetAgentLive(), true)
		case link.Frame:
			if al := x.Frame.GetAgentLive(); al != nil {
				d.Live(al, false)
			}
		}
	})
	wg.Wait()
}

type env struct {
	t    *testing.T
	gw   *fakegateway.Gateway
	root string
	hook string
	sock string
	user *account.User
	fns  Functions
	wait time.Duration
	age  time.Duration
	dir  *Directory
	stop func()
	log  *testLog

	steps   atomic.Int64
	looks   atomic.Int64
	tidied  atomic.Int64
	decided atomic.Int64
	gitRuns atomic.Bool
	renames atomic.Bool
	inUse   atomic.Pointer[InUse]
	failed  atomic.Pointer[failure]
	onUse   func(*InUse)
	onStep  func(string)
}

type failure struct {
	frame *linkv1.AgentLive
	err   error
}

type testLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *testLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *testLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

var firstFiles = map[string]string{
	"paddock.yaml":  "instructions: AGENTS.md\n",
	"AGENTS.md":     "Be brief.\n",
	"bin/run":       "#!/bin/sh\necho run\n",
	"skills/a/x.md": "x\n",
}

func newEnv(t *testing.T) *env {
	t.Helper()
	hook, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Chmod(filepath.Dir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, gw: fakegateway.New(t, "agt_1"), root: root, hook: hook, user: sandboxUser(root), log: &testLog{}}
	for _, dir := range []string{"home/user", "var/lib/paddock"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.user.Chown(filepath.Join(root, "home/user")); err != nil {
		t.Fatal(err)
	}
	e.write("sessions/ses_1/log", "a conversation\n")
	t.Cleanup(func() {
		if e.stop != nil {
			e.stop()
		}
		removeAll(root)
		if t.Failed() {
			t.Logf("the daemon's log:\n%s", e.log)
		}
	})
	return e
}

// aGitRuns is what paddockd is told. A git that has taken main away to rename it gives it back meanwhile.
func (e *env) aGitRuns() bool {
	if !e.renames.Swap(false) {
		return e.gitRuns.Load()
	}
	e.as(func() error { return os.Rename(e.copy(".git/main.away"), e.copy(".git/refs/heads/main")) })
	return true
}

func (e *env) renameMain() {
	e.t.Helper()
	e.quiet()
	e.as(func() error { return os.Rename(e.copy(".git/refs/heads/main"), e.copy(".git/main.away")) })
	e.renames.Store(true)
}

func (e *env) boot() {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done, started := make(chan struct{}), make(chan struct{})
	log := slog.New(slog.NewTextHandler(e.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	go func() {
		defer close(done)
		run(ctx, e.root, e.hook, e.gw.Client(), log, e.fns, e.step, Host{Use: e.used, Failed: e.unusable, Decided: func() { e.decided.Add(1) }}, func(d *Directory) {
			d.copy.gitRuns, d.copy.began = e.aGitRuns, d.copy.began.Add(-e.age)
			d.o.applyWait, e.dir = cmp.Or(e.wait, time.Minute), d
			close(started)
		})
	}()
	<-started
	e.stop = func() {
		cancel()
		<-done
		e.stop = nil
	}
}

func (e *env) bootProcess(killAt string, environ ...string) (wait func()) {
	e.t.Helper()
	if e.sock == "" {
		dir, err := os.MkdirTemp("", "gw")
		if err != nil {
			e.t.Fatal(err)
		}
		e.t.Cleanup(func() { os.RemoveAll(dir) })
		e.sock = filepath.Join(dir, "s")
		ln, err := net.Listen("unix", e.sock)
		if err != nil {
			e.t.Fatal(err)
		}
		e.gw.Serve(ln)
	}
	b, err := json.Marshal(child{Root: e.root, Gateway: e.sock, Hook: e.hook, KillAt: killAt})
	if err != nil {
		e.t.Fatal(err)
	}
	mark := fmt.Sprintf("%s/daemon-%d", e.root, time.Now().UnixNano())
	cmd := exec.Command(e.hook)
	cmd.Env = append(append(os.Environ(), environ...), childEnv+"="+string(b))
	for i, kv := range cmd.Env {
		if strings.HasPrefix(kv, "PATH=") {
			cmd.Env[i] = kv + ":" + mark
		}
	}
	cmd.Stderr = e.log
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	var once sync.Once
	wait = func() {
		once.Do(func() {
			cmd.Wait()
			for end := time.Now().Add(time.Minute); runs(mark); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					e.t.Error("a git of the daemon that was killed runs on")
					return
				}
			}
		})
	}
	e.stop = func() {
		cmd.Process.Kill()
		wait()
		e.stop = nil
	}
	return wait
}

func runs(mark string) bool {
	return slices.ContainsFunc(proctree.Snapshot(), func(p proctree.Process) bool {
		environ, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", p.PID))
		return err == nil && bytes.Contains(environ, []byte(mark))
	})
}

func (e *env) copy(name string) string { return filepath.Join(e.root, "home/user/.paddock", name) }

func (e *env) state(name string) string { return filepath.Join(e.root, "var/lib/paddock/agent", name) }

func (e *env) as(fn func() error) {
	e.t.Helper()
	if err := e.user.Do(fn); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) write(name, content string) {
	e.t.Helper()
	e.as(func() error {
		if err := os.MkdirAll(filepath.Dir(e.copy(name)), 0o755); err != nil {
			return err
		}
		return os.WriteFile(e.copy(name), []byte(content), 0o644)
	})
}

func (e *env) read(name string) string {
	b, err := os.ReadFile(e.copy(name))
	if err != nil {
		return "(" + err.Error() + ")"
	}
	return string(b)
}

func (e *env) try(dir string, args ...string) (string, error) {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), SessionEnv+"=ses_1")
	e.user.Cmd(cmd)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (e *env) git(args ...string) string {
	e.t.Helper()
	out, err := e.try(e.copy(""), append([]string{"git"}, args...)...)
	if err != nil {
		e.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

var softReset = regexp.MustCompile(`git (reset --soft [^,]+), then`)

// reset runs the git reset that a text of the daemon's names.
func (e *env) reset(text string) {
	e.t.Helper()
	m := softReset.FindStringSubmatch(text)
	if m == nil {
		e.t.Fatalf("no git reset in %q", text)
	}
	e.git(strings.Fields(m[1])...)
}

func (e *env) id(rev string) string { e.t.Helper(); return strings.TrimSpace(e.git("rev-parse", rev)) }

func (e *env) commit(message string) []string {
	e.t.Helper()
	e.git("add", "-A")
	return lines(e.git("commit", "-qm", message))
}

// hooked is a commit whose hook waits for the daemon.
type hooked struct {
	e    *env
	id   string
	cmd  *exec.Cmd
	out  *testLog
	done chan error
}

func (e *env) hooked(message string, more ...string) *hooked {
	e.t.Helper()
	requests := func() int {
		found, err := filepath.Glob(e.copy(".git/paddock/*.json"))
		if err != nil {
			e.t.Fatal(err)
		}
		return len(found)
	}
	before := requests()
	e.write("AGENTS.md", message+"\n")
	h := &hooked{e: e, cmd: exec.Command("git", append([]string{"commit", "-qam", message}, more...)...), out: &testLog{}, done: make(chan error, 1)}
	h.cmd.Dir, h.cmd.Env, h.cmd.Stdout, h.cmd.Stderr = e.copy(""), append(os.Environ(), SessionEnv+"=ses_1"), h.out, h.out
	e.user.Cmd(h.cmd)
	if h.cmd.SysProcAttr == nil {
		h.cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	h.cmd.SysProcAttr.Setpgid = true
	if err := h.cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	go func() { h.done <- h.cmd.Wait() }()
	e.t.Cleanup(h.kill)
	e.eventually("the hook of "+message+" waits", func() bool { return requests() > before || len(h.done) > 0 })
	h.id = e.id("HEAD")
	return h
}

func (h *hooked) kill() { _ = syscall.Kill(-h.cmd.Process.Pid, syscall.SIGKILL) }

func (h *hooked) printsLive() {
	h.e.t.Helper()
	select {
	case err := <-h.done:
		if want := "Live: " + h.id[:7] + "\n"; err != nil || h.out.String() != want {
			h.e.t.Errorf("git commit printed %q, %v, want %q", h.out, err, want)
		}
	case <-time.After(time.Minute):
		h.e.t.Fatalf("the commit %s never ends: %s", h.id, h.out)
	}
}

func (e *env) eventually(what string, cond func() bool) {
	e.t.Helper()
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	out, _ := e.try(e.copy(""), "git", "log", "--oneline", "--all", "--graph", "-20")
	e.t.Fatalf("not reached: %s\n%s", what, out)
}

func (e *env) settled() {
	e.t.Helper()
	live := e.gw.LiveCommit()
	e.eventually("the copy and origin are at the live version", func() bool {
		out, err := e.try(e.copy(""), "git", "rev-parse", "main", "origin/main", originRef)
		return err == nil && out == strings.Repeat(live+"\n", 3)
	})
}

func (e *env) settledOrigin() {
	e.t.Helper()
	e.eventually("origin is at the live version", func() bool {
		out, err := e.try(e.copy(""), "git", "rev-parse", originRef)
		return err == nil && out == e.gw.LiveCommit()+"\n"
	})
}

func (e *env) step(name string) {
	if name == "looks" {
		e.looks.Add(1)
		return
	}
	e.steps.Add(1)
	if e.onStep != nil {
		e.onStep(name)
	}
	if name == "tidied" {
		e.tidied.Add(1)
	}
}

func (e *env) used(u *InUse) {
	if e.onUse != nil {
		e.onUse(u)
	}
	e.inUse.Store(u)
	e.step("used")
}

func (e *env) unusable(al *linkv1.AgentLive, err error) {
	e.failed.Store(&failure{al, err})
	e.step("failed")
}

func (e *env) uses(commit string) *Version {
	e.t.Helper()
	e.eventually("the version "+commit[:7]+" is in use", func() bool { return e.inUse.Load() != nil && e.inUse.Load().Live.Commit == commit })
	return e.inUse.Load().Live
}

func (e *env) tidy() {
	e.t.Helper()
	e.quiet()
	n := e.tidied.Load()
	e.dir.Tidy()
	e.eventually("the directory is tidied", func() bool { return e.tidied.Load() > n })
}

func (e *env) quiet() {
	for n := int64(-1); n != e.steps.Load(); time.Sleep(4 * pollEvery) {
		n = e.steps.Load()
	}
}

func (e *env) nothingKept() {
	e.t.Helper()
	e.eventually("no push is kept", func() bool {
		_, err := os.Stat(e.state("agt_1.git/kept.json"))
		return errors.Is(err, os.ErrNotExist)
	})
}

func (e *env) created() {
	e.t.Helper()
	e.eventually("the working copy", func() bool {
		_, err := os.Stat(e.state("agt_1.git/filled"))
		_, rerr := os.Stat(e.copy("README.md"))
		return err == nil && rerr == nil
	})
	e.settled()
}

func start(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.gw.SetDirectory(firstFiles)
	e.boot()
	e.created()
	return e
}

func lines(out string) []string {
	var got []string
	for line := range strings.Lines(out) {
		if line = strings.TrimRight(line, "\n"); strings.HasPrefix(line, "Live: ") || strings.HasPrefix(line, "Not live") || strings.HasPrefix(line, "Rejected: ") || strings.HasPrefix(line, "Nothing changed") || strings.HasPrefix(line, "  ") {
			got = append(got, line)
		}
	}
	return got
}
