// SPDX-License-Identifier: AGPL-3.0-only

package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/proctree"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const fakeEnv = "PADDOCK_FAKE_DAEMON"

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeEnv); mode != "" {
		os.Exit(fakeDaemon(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeDaemon(mode string, args []string) int {
	paths := daemon.Paths{Root: os.Getenv("PADDOCK_ROOT"), Socket: os.Getenv("PADDOCK_PLATFORM_SOCKET")}
	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	switch {
	case cmd == "restart" || cmd == "supervise" && len(args) == 1:
		env := fmt.Sprintf("PADDOCK_ROOT=%s\nHOME=%s\nPATH=%s\nSECRET=%s\nSOCKET=%s\n", os.Getenv("PADDOCK_ROOT"), os.Getenv("HOME"),
			os.Getenv("PATH"), os.Getenv("PADDOCK_TEST_SECRET"), os.Getenv("PADDOCK_PLATFORM_SOCKET"))
		os.WriteFile(filepath.Join(paths.Root, "restart.env"), []byte(env), 0o644)
		os.WriteFile(filepath.Join(paths.Root, "command"), []byte(cmd), 0o644)
		if f, err := os.OpenFile(filepath.Join(paths.Root, "commands"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintln(f, cmd)
			f.Close()
		}
		said, err := daemon.StartSupervisor(paths, paths.CurrentBinary(), cmd == "restart")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(said)
		return 0
	case cmd == "supervise" && mode == "stubborn":
		signal.Ignore(syscall.SIGTERM)
		defer daemon.SupervisorLock().Close()
		runtime.GC()
		time.Sleep(time.Hour)
		return 0
	case cmd == "supervise":
		log := slog.New(slog.NewTextHandler(os.Stderr, nil))
		restart := make(chan os.Signal, 1)
		signal.Notify(restart, syscall.SIGHUP)
		defer daemon.SupervisorLock().Close()
		if err := daemon.Supervise(ctx, daemon.SupervisorConfig{Paths: paths, User: account.Current(), Log: log}, restart); err != nil {
			return 1
		}
		return 0
	case cmd == "sandbox":
		lock, err := daemon.SandboxLock(paths)
		if err != nil {
			return 1
		}
		defer lock.Close()
		<-ctx.Done()
		return 0
	case cmd == "":
		lock, err := daemon.DaemonLock(paths)
		if err != nil {
			return 1
		}
		defer lock.Close()
		tools, err := net.Listen("tcp", os.Getenv(daemon.ToolAddrEnv))
		if err != nil {
			return 1
		}
		os.WriteFile(filepath.Join(paths.Root, "tools.addr"), []byte(tools.Addr().String()), 0o644)
		if _, err := net.Listen("unix", paths.PlatformSocket()); err != nil {
			return 1
		}
		child := exec.Command("sleep", "600")
		if err := child.Start(); err != nil {
			return 1
		}
		os.WriteFile(filepath.Join(paths.Root, "harness.pid"), []byte(strconv.Itoa(child.Process.Pid)), 0o644)
		<-ctx.Done()
		return 0
	}
	return 2
}

func fakeDaemonBin(t *testing.T, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "paddockd")
	body := fmt.Sprintf("#!/bin/sh\nGORACE=atexit_sleep_ms=0 %s=%s exec %q \"$@\"\n", fakeEnv, mode, exe)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func newProvider(t *testing.T, mode string) (*Provider, string) {
	t.Helper()
	home := t.TempDir()
	p, err := New(Config{Home: home, Daemon: fakeDaemonBin(t, mode), PathDirs: []string{"/harness/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	if mode == "stubborn" {
		p.grace = 2 * time.Second
	}
	return p, home
}

func TestContract(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	sandboxtest.Run(t, func(t *testing.T) sandboxtest.Setup {
		p, _ := newProvider(t, "normal")
		return sandboxtest.Setup{Provider: p, Image: Image, Inspect: sandboxtest.InspectRoot(p), RootOwner: me.Username,
			Listen: func(t *testing.T, id string) net.Listener {
				ln, err := net.Listen("unix", p.sandboxSocket(filepath.Join(p.agents, strings.TrimPrefix(id, IDPrefix))))
				if err != nil {
					t.Fatal(err)
				}
				return ln
			},
			Supervise: func(t *testing.T, id string) {
				if res := supervise(t, p, id, false); res.ExitCode != 0 {
					t.Fatalf("supervise = %+v", res)
				}
			}}
	})
}

func supervise(t *testing.T, p *Provider, id string, restart bool) sandbox.RunResult {
	t.Helper()
	res, err := p.RunRoot(context.Background(), id, daemonrelease.SuperviseScript(sandbox.ScriptRoot+"/"+daemonLink, 0, "", restart))
	if err != nil {
		t.Fatalf("supervise: %v", err)
	}
	return res
}

func alive(pid int) bool {
	return syscall.Kill(pid, 0) == nil && !zombie(pid)
}

func zombie(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil && !errors.As(err, new(*exec.ExitError)) {
		return false
	}
	return strings.TrimSpace(string(out)) == "" || strings.HasPrefix(string(out), "Z")
}

func ended(pid int) bool {
	for deadline := time.Now().Add(time.Minute); alive(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

func waitFile(t *testing.T, name string) string {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		b, err := os.ReadFile(name)
		if err == nil && len(b) > 0 {
			return string(b)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never written", name)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func create(t *testing.T, p *Provider, agent string) (string, string) {
	t.Helper()
	ctx := context.Background()
	id, err := p.Create(ctx, sandbox.CreateRequest{Image: Image, Metadata: map[string]string{"paddock_agent_id": agent, "paddock_env": "local"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Kill(context.Background(), id) })
	return id, filepath.Join(p.agents, agent)
}

func TestDirectoryLayoutAndRecord(t *testing.T) {
	p, home := newProvider(t, "normal")
	id, root := create(t, p, "agt_layout")
	if id != "local-agt_layout" || root != filepath.Join(home, "agents", "agt_layout") {
		t.Fatalf("id %s root %s", id, root)
	}
	for _, d := range layout {
		if fi, err := os.Stat(filepath.Join(root, d)); err != nil || !fi.IsDir() {
			t.Errorf("%s missing: %v", d, err)
		}
	}
	var r record
	b, err := os.ReadFile(filepath.Join(root, recordFile))
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err != nil || r.ID != id || r.Image != Image || r.Metadata["paddock_agent_id"] != "agt_layout" || r.CreatedAt.IsZero() {
		t.Fatalf("record %+v, %v", r, err)
	}
	sb, err := p.KeepAlive(context.Background(), id)
	if err != nil || sb.State != sandbox.StatePaused || !sb.RunEnd.IsZero() {
		t.Fatalf("a new directory is %+v, %v; want paused with no run end", sb, err)
	}
	if fi, err := os.Stat(filepath.Join(root, "etc/paddock")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("etc/paddock %v, %v; want 0700", fi, err)
	}
	if _, err := p.Create(context.Background(), sandbox.CreateRequest{Metadata: map[string]string{"paddock_agent_id": "../x"}}); err == nil {
		t.Fatal("an agent ID with a path separator was accepted")
	}
}

func TestSuperviseEnvironmentAndPause(t *testing.T) {
	t.Setenv("PADDOCK_TEST_SECRET", "must-not-leak")
	t.Setenv("LANG", "en_US.UTF-8")
	p, _ := newProvider(t, "normal")
	ctx := context.Background()
	id, root := create(t, p, "agt_env")
	if r, err := p.Resume(ctx, id); err != nil || len(r.Env) != 0 {
		t.Fatalf("Resume = %+v, %v", r, err)
	}
	if target, err := os.Readlink(filepath.Join(root, daemonLink)); err != nil || target != p.daemon {
		t.Fatalf("current paddockd -> %q, %v", target, err)
	}
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StatePaused {
		t.Fatalf("Get after Resume = %+v, %v; want paused until paddockd supervise", sb, err)
	}
	if res := supervise(t, p, id, false); res.ExitCode != 0 {
		t.Fatalf("supervise = %+v", res)
	}
	env := waitFile(t, filepath.Join(root, "restart.env"))
	sock := p.socket(root)
	if len(sock) > maxSocketPath || !strings.HasPrefix(sock, SocketDir(os.Getenv)+"/") {
		t.Fatalf("socket path = %s", sock)
	}
	for _, want := range []string{"PADDOCK_ROOT=" + root + "\n", "HOME=" + filepath.Join(root, "home/user") + "\n", "PATH=/harness/bin:", "SECRET=\n", "SOCKET=" + sock + "\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("daemon environment lacks %q:\n%s", want, env)
		}
	}
	harness, _ := strconv.Atoi(waitFile(t, filepath.Join(root, "harness.pid")))
	sup, ok := supervisor(root)
	if !ok || !alive(sup) || !alive(harness) {
		t.Fatalf("supervisor %d running %v, harness %d", sup, ok, harness)
	}
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StateRunning {
		t.Fatalf("Get with the supervisor running = %+v, %v", sb, err)
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("the daemon's socket = %v, %v", fi, err)
	}
	if err := p.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("Pause left the socket: %v", err)
	}
	if !ended(sup) || !ended(harness) {
		t.Fatalf("after Pause supervisor alive %v, harness alive %v", alive(sup), alive(harness))
	}
	if _, err := os.Stat(filepath.Join(root, "home/user/workspace")); err != nil {
		t.Fatalf("Pause removed the directory: %v", err)
	}
}

func TestAStartDoesNotNeedThePortOfTheLastOne(t *testing.T) {
	p, _ := newProvider(t, "normal")
	ctx := context.Background()
	id, root := create(t, p, "agt_port")
	start := func() string {
		t.Helper()
		if _, err := p.Resume(ctx, id); err != nil {
			t.Fatal(err)
		}
		if res := supervise(t, p, id, false); res.ExitCode != 0 {
			t.Fatalf("supervise = %+v", res)
		}
		return waitFile(t, filepath.Join(root, "tools.addr"))
	}
	first := start()
	if err := p.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "tools.addr")); err != nil {
		t.Fatal(err)
	}
	other, err := net.Listen("tcp", first)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if second := start(); second == first {
		t.Fatalf("the tool server listens on %s, which is another program's", second)
	}
}

func TestResumeStopsASandboxRunningAnotherPaddockd(t *testing.T) {
	p, _ := newProvider(t, "normal")
	ctx := context.Background()
	id, root := create(t, p, "agt_restart")
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	for i, restart := range []bool{false, true} {
		if res := supervise(t, p, id, restart); res.ExitCode != 0 {
			t.Fatalf("supervise %d = %+v", i, res)
		}
		if i == 0 {
			waitFile(t, filepath.Join(root, "harness.pid"))
		}
	}
	if got, _ := os.ReadFile(filepath.Join(root, "commands")); string(got) != "supervise\nrestart\n" {
		t.Fatalf("commands %q; want one for each", got)
	}
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StateRunning {
		t.Fatalf("Get after a Resume with the same paddockd = %+v, %v; want running", sb, err)
	}
	p.daemon = fakeDaemonBin(t, "normal")
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StatePaused {
		t.Fatalf("Get after a Resume with another paddockd = %+v, %v; want paused", sb, err)
	}
	if target, _ := os.Readlink(filepath.Join(root, daemonLink)); target != p.daemon {
		t.Fatalf("current paddockd -> %q, want %q", target, p.daemon)
	}
}

func TestRebootStopsTheProcessTree(t *testing.T) {
	p, _ := newProvider(t, "normal")
	ctx := context.Background()
	id, root := create(t, p, "agt_reboot")
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	if res := supervise(t, p, id, false); res.ExitCode != 0 {
		t.Fatalf("supervise = %+v", res)
	}
	harness, _ := strconv.Atoi(waitFile(t, filepath.Join(root, "harness.pid")))
	if err := p.Reboot(ctx, id); err != nil {
		t.Fatal(err)
	}
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StatePaused {
		t.Fatalf("Get after Reboot = %+v, %v; want paused until paddockd supervise", sb, err)
	}
	if !ended(harness) {
		t.Fatalf("harness %d survived Reboot", harness)
	}
}

func TestKillRemovesReadOnlyDirectories(t *testing.T) {
	p, _ := newProvider(t, "normal")
	id, root := create(t, p, "agt_modcache")
	mod := filepath.Join(root, "home/user/go/pkg/mod/gopkg.in/yaml.v3@v3.0.1")
	if err := os.MkdirAll(mod, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mod, "decode_test.go"), []byte("package yaml\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{mod, filepath.Dir(mod)} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Kill(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the agent's directory is left: %v", err)
	}
}

func TestPauseKillsAStubbornSupervisor(t *testing.T) {
	p, _ := newProvider(t, "stubborn")
	ctx := context.Background()
	id, root := create(t, p, "agt_stubborn")
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	if res := supervise(t, p, id, false); res.ExitCode != 0 {
		t.Fatalf("supervise = %+v", res)
	}
	deadline := time.Now().Add(time.Minute)
	var sup int
	for {
		var ok bool
		if sup, ok = supervisor(root); ok && sup > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the supervisor never took the lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	start := time.Now()
	if err := p.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < p.grace {
		t.Fatalf("Pause returned after %s, before the grace period", time.Since(start))
	}
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StatePaused {
		t.Fatalf("Get after Pause = %+v, %v", sb, err)
	}
	if !ended(sup) {
		t.Fatalf("supervisor %d survived SIGKILL", sup)
	}
}

func TestPauseEndsWhatOutlivedItsSupervisor(t *testing.T) {
	p, _ := newProvider(t, "normal")
	ctx := context.Background()
	id, root := create(t, p, "agt_orphans")
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	if res := supervise(t, p, id, false); res.ExitCode != 0 {
		t.Fatalf("supervise = %+v", res)
	}
	harness, _ := strconv.Atoi(waitFile(t, filepath.Join(root, "harness.pid")))
	left := map[string]int{"harness": harness}
	for what, lock := range map[string]string{"daemon": sandboxlayout.DaemonLock, "sandbox service": sandboxlayout.SandboxLock} {
		for deadline := time.Now().Add(time.Minute); left[what] == 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the %s never took its lock", what)
			}
			left[what], _ = proctree.Holder(filepath.Join(root, lock))
		}
	}
	sup, _ := supervisor(root)
	if err := syscall.Kill(sup, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	for alive(sup) {
		time.Sleep(20 * time.Millisecond)
	}
	for what, pid := range left {
		if !alive(pid) {
			t.Fatalf("the %s %d went with its supervisor", what, pid)
		}
	}
	if err := p.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	for what, pid := range left {
		if !ended(pid) {
			t.Errorf("the %s %d survived Pause", what, pid)
		}
	}
	for _, sock := range []string{p.socket(root), p.sandboxSocket(root)} {
		if _, err := os.Stat(sock); !os.IsNotExist(err) {
			t.Errorf("Pause left the socket %s: %v", sock, err)
		}
	}
}

func TestPauseFailsAsLongAsALockIsHeld(t *testing.T) {
	p, _ := newProvider(t, "normal")
	p.grace = 200 * time.Millisecond
	ctx := context.Background()
	id, root := create(t, p, "agt_held")
	for _, lock := range []string{sandboxlayout.SupervisorLock, sandboxlayout.DaemonLock, sandboxlayout.SandboxLock} {
		f, err := os.Create(filepath.Join(root, lock))
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		if err := p.Pause(ctx, id); sandboxtest.Sort(err) != sandboxtest.Again || !strings.Contains(err.Error(), filepath.Base(lock)+" is still held") {
			t.Errorf("Pause while %s is held = %v", lock, err)
		}
		f.Close()
		if err := p.Pause(ctx, id); err != nil {
			t.Errorf("Pause once %s is free = %v", lock, err)
		}
	}
}

func TestAKillThatTakesLongIsNoFailedPause(t *testing.T) {
	root, p := t.TempDir(), &Provider{grace: 50 * time.Millisecond}
	lock, err := os.Create(filepath.Join(root, "held.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(lock, os.Getpid())
	kill := func(int) {
		time.Sleep(2 * p.grace)
		lock.Close()
	}
	if err := p.end(t.Context(), root, kill, []string{"held.lock"}); err != nil {
		t.Fatal(err)
	}
}

func TestResumeWithAnotherPaddockdFailsAsLongAsALockIsHeld(t *testing.T) {
	p, _ := newProvider(t, "normal")
	p.grace = 200 * time.Millisecond
	ctx := context.Background()
	id, root := create(t, p, "agt_renewed")
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(root, sandboxlayout.DaemonLock))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	p.daemon = fakeDaemonBin(t, "normal")
	for range 2 {
		if _, err := p.Resume(ctx, id); sandboxtest.Sort(err) != sandboxtest.Again {
			t.Fatalf("Resume while the other paddockd still runs = %v", err)
		}
	}
	f.Close()
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	if target, _ := os.Readlink(filepath.Join(root, daemonLink)); target != p.daemon {
		t.Fatalf("current paddockd -> %q, want %q", target, p.daemon)
	}
}

func TestSuperviseWithoutBinary(t *testing.T) {
	home := t.TempDir()
	p, err := New(Config{Home: home, Daemon: filepath.Join(home, "missing-paddockd")})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := create(t, p, "agt_nobin")
	if _, err := p.Resume(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if res := supervise(t, p, id, false); res.ExitCode != 127 {
		t.Fatalf("supervise = %+v; want exit 127", res)
	}
}

func TestDirectoryRemovedByHandIsNotFound(t *testing.T) {
	p, _ := newProvider(t, "normal")
	id, root := create(t, p, "agt_gone")
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := p.Resume(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Resume = %v", err)
	}
	if err := p.Pause(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Pause = %v", err)
	}
	if _, err := p.KeepAlive(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive = %v", err)
	}
	if _, err := p.RunRoot(ctx, id, "true"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("RunRoot = %v", err)
	}
	if _, err := p.Upload(ctx, id, nil); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Upload = %v", err)
	}
	if _, err := p.Connect(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Connect = %v", err)
	}
}

func TestConnectWithNothingListeningIsTransient(t *testing.T) {
	p, _ := newProvider(t, "normal")
	id, _ := create(t, p, "agt_noservice")
	if _, err := p.Connect(context.Background(), id); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("Connect = %v, want transient", err)
	}
}

func TestEnvironment(t *testing.T) {
	env := Environment("/r", "/tmp/paddock-501/s.sock", "/tmp/paddock-501/b.sock", []string{"/h1", "/h2"}, []string{"PATH=/usr/bin", "USER=ada", "LC_ALL=C", "ANTHROPIC_API_KEY=k", "HOME=/Users/ada", "TMPDIR=/tmp/x", "PADDOCK_DATABASE_URL=x"})
	got := strings.Join(env, " ")
	want := "PADDOCK_ROOT=/r HOME=/r/home/user PATH=/h1:/h2:/usr/bin PADDOCK_PLATFORM_SOCKET=/tmp/paddock-501/s.sock PADDOCK_SANDBOX_ADDR=unix:///tmp/paddock-501/b.sock PADDOCK_TOOL_ADDR=127.0.0.1:0 USER=ada LC_ALL=C TMPDIR=/tmp/x"
	if got != want {
		t.Fatalf("Environment =\n%s\nwant\n%s", got, want)
	}
}

func TestTheFilesStayInsideTheAgentDirectory(t *testing.T) {
	p, _ := newProvider(t, "normal")
	id, root := create(t, p, "agt_contained")
	ctx := context.Background()
	outside := t.TempDir()
	files := sandbox.Files{Env: []string{"A=1"}, Keys: "k", Secrets: sandbox.Secrets{Credentials: []sandbox.Credential{{Audience: "gateway", Token: "tok"}}}}
	if err := sandboxtest.Write(ctx, p, id, files); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(root, "etc/paddock/credentials/gateway")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("credential %v, %v", fi, err)
	}
	for _, link := range []string{"etc/paddock/secrets.json", "etc/paddock/runtime-keys", "etc/paddock/credentials", "etc/paddock", "etc"} {
		if err := os.RemoveAll(filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
		if err := sandboxtest.Write(ctx, p, id, files); err == nil {
			t.Errorf("the files were written although %s is a link out", link)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Fatalf("a write through %s escaped the agent's directory: %v", link, entries)
		}
	}
}

func TestRunRootReturnsWhileABackgroundJobHoldsTheOutput(t *testing.T) {
	p, _ := newProvider(t, "normal")
	id, _ := create(t, p, "agt_background")
	pid := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		if b, err := os.ReadFile(pid); err == nil {
			exec.Command("kill", strings.TrimSpace(string(b))).Run()
		}
	})
	for _, c := range []struct {
		desc    string
		timeout time.Duration
	}{{"exited", time.Minute}, {"cancelled", 300 * time.Millisecond}} {
		script := "sleep 120 & echo $! > " + pid + "; echo ok"
		if c.desc == "cancelled" {
			script += "; sleep 120"
		}
		ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
		start := time.Now()
		res, err := p.RunRoot(ctx, id, script)
		cancel()
		if took := time.Since(start); took > time.Minute {
			t.Fatalf("%s: RunRoot took %s", c.desc, took)
		}
		if c.desc == "exited" && (err != nil || res.ExitCode != 0 || res.Stdout != "ok\n") {
			t.Fatalf("%s: %+v %v", c.desc, res, err)
		}
		if c.desc == "cancelled" && err == nil {
			t.Fatalf("%s: no error: %+v", c.desc, res)
		}
		if b, err := os.ReadFile(pid); err == nil {
			exec.Command("kill", strings.TrimSpace(string(b))).Run()
		}
	}
}
