// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

// fakeDaemon is a sandbox whose paddockd does one thing after the other, one for each start, and then sleeps. It is release
// 1.0.0, and 2.0.0 is there as well. Its sandbox service ends when it is asked to, but not while there is a file "busy".
//
// A shell cannot trap a signal that was ignored when it started, as SIGHUP is under nohup. It is not while this process
// listens for it.
func fakeDaemon(t *testing.T, runs ...string) (paths Paths, record func() []string) {
	t.Helper()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(hup) })
	paths = Paths{Root: t.TempDir()}
	log := filepath.Join(paths.Root, "runs")
	body := "#!/bin/sh\nBIN=" + paths.BinDir() + "\nLOG=" + log + "\ncase \"$1\" in\n" +
		"sandbox) trap 'while [ -e $BIN/busy ]; do sleep 0.02; done; exit 0' HUP\n" +
		"  readlink $BIN/current >> $LOG.release; echo $$ >> $LOG.sandbox; sleep 60 & wait ;;\n" +
		"esac\n" +
		"echo \"$PADDOCK_START/$PADDOCK_PREVIOUS_VERSION\" >> " + log + "\n" +
		"echo \"$(id -u) $HOME\" >> " + log + ".who\n" +
		"n=$(wc -l < " + log + " | tr -d ' ')\ncase $n in\n"
	for i, r := range runs {
		body += "  " + strconv.Itoa(i+1) + ") " + r + " ;;\n"
	}
	body += "esac\nsleep 60 & wait\n"
	for _, version := range []string{"1.0.0", "2.0.0"} {
		if err := errors.Join(os.MkdirAll(filepath.Join(paths.BinDir(), version), 0o755), os.WriteFile(filepath.Join(paths.BinDir(), version, "paddockd"), []byte(body), 0o755)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("1.0.0", filepath.Join(paths.BinDir(), "current")); err != nil {
		t.Fatal(err)
	}
	return paths, func() []string {
		data, _ := os.ReadFile(log)
		return strings.Fields(string(data))
	}
}

const updates = "until [ -s $LOG.sandbox ]; do sleep 0.02; done; ln -sfn 2.0.0 $BIN/current; exit 75"

const updatesUnheard = "until [ $(wc -l < $LOG.sandbox) = 2 ]; do sleep 0.02; done; ln -sfn 1.0.0 $BIN/current; exit 77"

func sandboxPIDs(paths Paths) []string {
	data, _ := os.ReadFile(filepath.Join(paths.Root, "runs.sandbox"))
	return strings.Fields(string(data))
}

func supervise(t *testing.T, paths Paths, pause time.Duration, restart <-chan os.Signal) (stop func()) {
	t.Helper()
	return superviseAs(t, account.Current(), paths, pause, restart)
}

func superviseAs(t *testing.T, u *account.User, paths Paths, pause time.Duration, restart <-chan os.Signal) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Supervise(ctx, SupervisorConfig{Paths: paths, User: u, Log: slog.New(slog.DiscardHandler), pause: pause}, restart)
	}()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return stop
}

func TestSuperviseStartReasons(t *testing.T) {
	paths, runs := fakeDaemon(t, updates, updatesUnheard, "exit 76", "exit 3", "exit 0")
	stop := supervise(t, paths, 50*time.Millisecond, nil)
	waitUntil(t, func() bool { return len(runs()) == 6 && len(sandboxPIDs(paths)) == 3 })
	stop()
	want := []string{"START_FIRST_BOOT/", "START_UPDATE/1.0.0", "START_UPDATE/1.0.0", "START_RESTART/", "START_CRASH/", "START_CRASH/"}
	if got := runs(); !slices.Equal(got, want) {
		t.Errorf("start reasons %q, want %q", got, want)
	}
	if _, err := os.Stat(paths.FirstBootMarker()); err != nil {
		t.Errorf("the first-boot marker: %v", err)
	}
	if services, _ := os.ReadFile(filepath.Join(paths.Root, "runs.release")); string(services) != "1.0.0\n2.0.0\n1.0.0\n" {
		t.Errorf("sandbox services of the releases %q, want one for each update, which outlives the daemon's other ends", services)
	}

	stop = supervise(t, paths, 50*time.Millisecond, nil)
	waitUntil(t, func() bool { return len(runs()) == 7 })
	stop()
	if got := runs()[6]; got != "START_REBOOT/" {
		t.Errorf("a second supervisor on the same disk started the daemon with %q, want START_REBOOT", got)
	}
}

func TestSuperviseLeavesABusySandboxServiceAtAnUpdate(t *testing.T) {
	paths, runs := fakeDaemon(t, updates)
	busy := filepath.Join(paths.BinDir(), "busy")
	if err := os.WriteFile(busy, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	stop := supervise(t, paths, 20*time.Millisecond, nil)
	defer stop()
	waitUntil(t, func() bool { return len(runs()) == 2 })
	time.Sleep(200 * time.Millisecond)
	first := sandboxPIDs(paths)
	if pid, _ := strconv.Atoi(first[0]); len(first) != 1 || syscall.Kill(pid, 0) != nil {
		t.Fatalf("sandbox services %q, want the busy one to go on", first)
	}
	if err := os.Remove(busy); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return len(sandboxPIDs(paths)) == 2 })
}

func TestSuperviseUpdateWithoutAVersion(t *testing.T) {
	paths, runs := fakeDaemon(t, "exit 75")
	current := filepath.Join(paths.BinDir(), "current")
	if err := errors.Join(os.Remove(current), os.Rename(filepath.Join(paths.BinDir(), "1.0.0"), current)); err != nil {
		t.Fatal(err)
	}
	stop := supervise(t, paths, 20*time.Millisecond, nil)
	waitUntil(t, func() bool { return len(runs()) == 2 })
	stop()
	if got := runs()[1]; got != "START_CRASH/" {
		t.Errorf("an update exit with no known version restarted the daemon with %q, want START_CRASH", got)
	}
}

func TestSuperviseBacksOffCrashesOnly(t *testing.T) {
	for code, pause := range map[string]time.Duration{"75": time.Hour, "76": time.Hour, "77": 2 * time.Second, "1": 2 * time.Second, "0": 2 * time.Second} {
		t.Run(code, func(t *testing.T) {
			paths, runs := fakeDaemon(t, "exit "+code)
			start := time.Now()
			stop := supervise(t, paths, pause, nil)
			defer stop()
			waitUntil(t, func() bool { return len(runs()) == 2 })
			if waited := time.Since(start); pause < time.Hour && waited < pause {
				t.Errorf("exit %s restarted after %v, want a pause of %v", code, waited, pause)
			}
		})
	}
}

func TestSuperviseForwardsRestart(t *testing.T) {
	paths, runs := fakeDaemon(t, "trap 'exit 76' HUP; echo > $BIN/ready; sleep 60 & wait")
	ready := filepath.Join(paths.BinDir(), "ready")
	restart := make(chan os.Signal, 1)
	stop := supervise(t, paths, 20*time.Millisecond, restart)
	defer stop()
	waitUntil(t, func() bool { _, err := os.Stat(ready); return err == nil })
	restart <- syscall.SIGHUP
	waitUntil(t, func() bool { return len(runs()) == 2 })
	if got := runs()[1]; got != "START_RESTART/" {
		t.Errorf("after paddockd restart the daemon started with %q, want START_RESTART", got)
	}
}

func TestSuperviseRestartsTheSandboxService(t *testing.T) {
	paths, _ := fakeDaemon(t)
	stop := supervise(t, paths, 20*time.Millisecond, nil)
	waitUntil(t, func() bool { return len(sandboxPIDs(paths)) == 1 })
	first, _ := strconv.Atoi(sandboxPIDs(paths)[0])
	syscall.Kill(first, syscall.SIGKILL)
	waitUntil(t, func() bool { return len(sandboxPIDs(paths)) == 2 })
	stop()
	second, _ := strconv.Atoi(sandboxPIDs(paths)[1])
	if syscall.Kill(second, 0) == nil {
		t.Error("the sandbox service outlived the supervisor")
	}
}

func TestSuperviseAdoptsARunningSandboxService(t *testing.T) {
	paths, runs := fakeDaemon(t)
	held := exec.Command("sleep", "60")
	held.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := held.Start(); err != nil {
		t.Fatal(err)
	}
	pid := held.Process.Pid
	defer syscall.Kill(-pid, syscall.SIGKILL)
	lock, err := SandboxLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	lock.Truncate(0)
	lock.WriteAt([]byte(strconv.Itoa(pid)+"\n"), 0)

	stop := supervise(t, paths, 20*time.Millisecond, nil)
	waitUntil(t, func() bool { return len(runs()) == 1 })
	stop()
	if got := sandboxPIDs(paths); len(got) != 0 {
		t.Fatalf("sandbox services %q started, want the running one adopted", got)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Error("the adopted sandbox service outlived the supervisor")
	}
}

func TestSuperviseRunsTheSandboxServiceAsTheUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	paths, _ := fakeDaemon(t)
	os.Chmod(paths.Root, 0o777)
	os.Chmod(filepath.Dir(paths.Root), 0o755)
	u := &account.User{UID: 65534, GID: 65534, Name: "nobody", Home: paths.UserHome(), Switch: true}
	stop := superviseAs(t, u, paths, 20*time.Millisecond, nil)
	defer stop()
	waitUntil(t, func() bool { return len(sandboxPIDs(paths)) == 1 })
	status, err := os.ReadFile("/proc/" + sandboxPIDs(paths)[0] + "/status")
	if err != nil || !strings.Contains(string(status), "\nUid:\t65534\t") {
		t.Fatalf("the sandbox service's status: %v\n%s", err, status)
	}
	if fi, err := os.Stat(paths.join(sandboxlayout.SandboxLock)); err != nil || fi.Sys().(*syscall.Stat_t).Uid != 65534 {
		t.Fatalf("the sandbox service's lock is not the user's: %v", err)
	}
	waitUntil(t, func() bool {
		who, _ := os.ReadFile(filepath.Join(paths.Root, "runs.who"))
		return len(who) > 0
	})
	who, _ := os.ReadFile(filepath.Join(paths.Root, "runs.who"))
	if got := strings.TrimSpace(string(who)); got != "0 "+paths.UserHome() {
		t.Fatalf("the daemon runs as %q, want root with the user's home", got)
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSwapWake(t *testing.T) {
	paths := Paths{Root: t.TempDir()}
	for i, c := range []struct {
		wake int64
		id   string
		want int64
	}{{3, "", 0}, {7, "", 3}, {9, "a", 7}, {9, "a", 7}, {9, "b", 9}, {9, "b", 9}, {10, "c", 9}, {10, "", 10}} {
		got, err := SwapWake(paths, c.wake, c.id)
		if err != nil || got != c.want {
			t.Fatalf("SwapWake %d = %d, %v; want %d", i, got, err, c.want)
		}
	}
	if err := os.WriteFile(paths.WakeFile(), []byte("4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got, err := SwapWake(paths, 5, "d"); err != nil || got != 4 {
			t.Fatalf("SwapWake on the file of paddockd 0.2.3 = %d, %v; want 4", got, err)
		}
	}
}

func TestDaemonLock(t *testing.T) {
	paths := Paths{Root: t.TempDir()}
	l, err := DaemonLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DaemonLock(paths); err == nil {
		t.Fatal("a second daemon took the lock")
	}
	l.Close()
	l, err = DaemonLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

// TestSuperviseEndsWhatACrashLeaves: what is left has time to write down what it has only in memory.
func TestSuperviseEndsWhatACrashLeaves(t *testing.T) {
	const writes = "(trap 'sleep 0.05; echo > $BIN/written; exit' TERM; echo > $BIN/a; sleep 1000 & wait) & "
	const stays = "(trap '' TERM; echo > $BIN/b; while :; do sleep 0.02; done) & echo $! >> $BIN/left; "
	const crash = "until [ -e $BIN/a ] && [ -e $BIN/b ]; do sleep 0.02; done; kill -9 $$"
	paths, runs := fakeDaemon(t, "sleep 1000 & echo $! >> $BIN/left; exit 76", writes+stays+crash)
	stop := supervise(t, paths, 20*time.Millisecond, nil)
	waitUntil(t, func() bool { return len(runs()) == 3 && len(sandboxPIDs(paths)) == 1 })
	if got := runs()[2]; got != "START_CRASH/" {
		t.Fatalf("the daemon that was killed is followed by one with %q", got)
	}
	if _, err := os.Stat(filepath.Join(paths.BinDir(), "written")); err != nil {
		t.Errorf("a process that writes at SIGTERM: %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(paths.BinDir(), "left"))
	left := strings.Fields(string(data))
	if len(left) != 2 {
		t.Fatalf("the daemons left %q", left)
	}
	alive := func(pid string) bool {
		n, _ := strconv.Atoi(pid)
		return syscall.Kill(n, 0) == nil
	}
	waitUntil(t, func() bool { return !alive(left[0]) && !alive(left[1]) })
	if services := sandboxPIDs(paths); len(services) != 1 || !alive(services[0]) {
		t.Errorf("sandbox services %q, want the first to go on", services)
	}
	stop()
}

func TestInstallReleaseKeepsTheOneThatRuns(t *testing.T) {
	var downloads atomic.Int32
	releases := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		if r.URL.Path == "/cut" {
			w.Header().Set("Content-Length", "1000")
		}
		w.Write([]byte(r.URL.Path))
	}))
	defer releases.Close()
	paths := Paths{Root: t.TempDir()}
	installed := func() (current string, versions []string) {
		current, _ = os.Readlink(filepath.Join(paths.BinDir(), "current"))
		entries, _ := os.ReadDir(paths.BinDir())
		for _, e := range entries {
			if e.IsDir() {
				versions = append(versions, e.Name())
			}
		}
		return current, versions
	}
	for i, version := range []string{"0.1.0", "0.2.0", "0.3.0"} {
		commit, err := installRelease(t.Context(), paths, &linkv1.DaemonRelease{Version: version, Url: releases.URL + "/" + version})
		if err != nil {
			t.Fatal(err)
		}
		if current, _ := installed(); current == version {
			t.Errorf("%s is current before the daemon is quiet", version)
		}
		if commit, err = installRelease(t.Context(), paths, &linkv1.DaemonRelease{Version: version, Url: releases.URL + "/" + version}); err != nil || int(downloads.Load()) != i+1 {
			t.Errorf("a release that is there: %v after %d downloads, want %d", err, downloads.Load(), i+1)
		}
		if err := commit(); err != nil {
			t.Fatal(err)
		}
		want := []string{"0.1.0", "0.2.0", "0.3.0"}[max(0, i-1) : i+1]
		if current, versions := installed(); current != version || !slices.Equal(versions, want) {
			t.Errorf("after %s: %s is current among %q, want %q", version, current, versions, want)
		}
		if data, _ := os.ReadFile(paths.CurrentBinary()); string(data) != "/"+version {
			t.Errorf("the current binary is %q", data)
		}
	}
	cut := &linkv1.DaemonRelease{Version: "0.4.0", Url: releases.URL + "/cut"}
	for _, rel := range []*linkv1.DaemonRelease{{Version: "../x", Url: releases.URL}, {Url: releases.URL}, {Version: "0.4.0", Url: "http://127.0.0.1:1"}, cut, cut} {
		if _, err := installRelease(t.Context(), paths, rel); err == nil {
			t.Errorf("installed %v", rel)
		}
	}
}
