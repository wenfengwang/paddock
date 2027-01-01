// SPDX-License-Identifier: AGPL-3.0-only

package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
)

type env struct {
	t *testing.T
	o Options
	s *Setup
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, o: Options{Record: filepath.Join(t.TempDir(), "setup.json"), Workspace: t.TempDir(), User: account.Current()}}
	e.open()
	return e
}

func (e *env) open() {
	e.t.Helper()
	s, err := Open(e.o)
	if err != nil {
		e.t.Fatal(err)
	}
	e.s = s
}

func (e *env) version(commit, script string, mode os.FileMode) *directory.Version {
	e.t.Helper()
	v := &directory.Version{Commit: commit, Dir: e.t.TempDir(), Setup: "setup.sh"}
	if err := os.WriteFile(filepath.Join(v.Dir, v.Setup), []byte(script), mode); err != nil {
		e.t.Fatal(err)
	}
	return v
}

func (e *env) wantRecord(want Result) {
	e.t.Helper()
	e.open()
	if e.s.result != want {
		e.t.Fatalf("the record is %+v, want %+v", e.s.result, want)
	}
	if due := want.State == Running; e.s.Due() != due {
		e.t.Fatalf("setup is due: %v, want %v", !due, due)
	}
}

func (e *env) file(name string) string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.o.Workspace, name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		e.t.Fatal(err)
	}
	return string(b)
}

func TestTheScriptRunsOnceInASandbox(t *testing.T) {
	e := newEnv(t)
	t.Setenv("PADDOCK_SETUP_INHERITED", "daemon")
	if !e.s.Due() {
		t.Fatal("setup is not due in a new sandbox")
	}
	v := e.version("c1", "echo \"$PADDOCK_SETUP_INHERITED $FROM_AGENT\" >> setup.log\n", 0o644)
	if ran, err := e.s.Run(t.Context(), v, map[string]string{"FROM_AGENT": "agent"}); err != nil || !ran {
		t.Fatalf("ran %v, %v", ran, err)
	}
	if got := e.file("setup.log"); got != "daemon agent\n" {
		t.Fatalf("setup.log is %q", got)
	}
	e.wantRecord(Result{State: Completed, Commit: "c1", Runs: 1})
}

func TestAScriptRunsWithItsInterpreter(t *testing.T) {
	e := newEnv(t)
	v := e.version("c1", "#!/usr/bin/env -S sh -e\nfalse\necho reached > setup.log\n", 0o755)
	if _, err := e.s.Run(t.Context(), v, nil); err == nil || e.file("setup.log") != "" {
		t.Fatalf("the script did not run under its own first line: %v", err)
	}
}

func TestAScriptThatIsAddedLaterDoesNotRunHere(t *testing.T) {
	e := newEnv(t)
	if ran, err := e.s.Run(t.Context(), &directory.Version{Commit: "c1", Dir: t.TempDir()}, nil); err != nil || ran {
		t.Fatalf("ran %v, %v", ran, err)
	}
	e.wantRecord(Result{State: None, Commit: "c1"})
}

func TestAFailedScriptSaysWhatItPrinted(t *testing.T) {
	e := newEnv(t)
	ran, err := e.s.Run(t.Context(), e.version("c1", "echo installing\necho broken >&2\nexit 3\n", 0o644), nil)
	const want = "setup.sh failed: exit status 3\ninstalling\nbroken\n"
	if !ran || err == nil || err.Error() != want {
		t.Fatalf("ran %v, %v; want %q", ran, err, want)
	}
	e.wantRecord(Result{State: Failed, Commit: "c1", Error: want, Runs: 1})
}

func TestOnlyTheEndOfALongOutputIsKept(t *testing.T) {
	e := newEnv(t)
	_, err := e.s.Run(t.Context(), e.version("c1", "seq -f 'line %06g' 1 5000\nexit 1\n", 0o644), nil)
	first, output, _ := strings.Cut(fmt.Sprint(err), "\n")
	if first != "setup.sh failed: exit status 1" || len(output) > outputTail || !strings.HasPrefix(output, "line ") || !strings.HasSuffix(output, "\nline 005000\n") {
		t.Fatalf("%q with %d bytes of output:\n%s", first, len(output), output)
	}
}

func alive(t *testing.T, pid string) bool {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimSpace(pid))
	if err != nil {
		t.Fatal(err)
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", n))
	if err != nil {
		return syscall.Kill(n, 0) == nil
	}
	return !strings.Contains(string(stat), ") Z ")
}

func TestAScriptThatTakesTooLongIsEndedWithItsChildren(t *testing.T) {
	e := newEnv(t)
	e.o.maxTime = 3 * time.Second
	e.open()
	_, err := e.s.Run(t.Context(), e.version("c1", "sleep 60 &\necho $! > pid\necho waiting\nwait\n", 0o644), nil)
	if err == nil || err.Error() != "setup.sh did not end within 3s\nwaiting\n" {
		t.Fatal(err)
	}
	pid := e.file("pid")
	for end := time.Now().Add(time.Minute); alive(t, pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the script's child %s still runs", pid)
		}
	}
	e.wantRecord(Result{State: Failed, Commit: "c1", Error: err.Error(), Runs: 1})
}

func TestAServerThatTheScriptStartsDoesNotHoldSetup(t *testing.T) {
	e := newEnv(t)
	ran, err := e.s.Run(t.Context(), e.version("c1", "sleep 60 &\necho $! > pid\n", 0o644), nil)
	pid := e.file("pid")
	t.Cleanup(func() {
		if n, err := strconv.Atoi(strings.TrimSpace(pid)); err == nil {
			_ = syscall.Kill(n, syscall.SIGKILL)
		}
	})
	if !ran || err != nil || !alive(t, pid) {
		t.Fatalf("ran %v, %v; the server runs: %v", ran, err, alive(t, pid))
	}
	e.wantRecord(Result{State: Completed, Commit: "c1", Runs: 1})
}

func TestAnInterruptedScriptRunsAgainThreeTimesAtMost(t *testing.T) {
	e := newEnv(t)
	for n := 1; n <= maxRuns; n++ {
		ctx, cancel := context.WithCancel(t.Context())
		v := e.version(fmt.Sprintf("c%d", n), "echo ran >> setup.log\ntouch started\nsleep 60\n", 0o644)
		go func() {
			for {
				if _, err := os.Stat(filepath.Join(e.o.Workspace, "started")); err == nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
		}()
		if _, err := e.s.Run(ctx, v, nil); err == nil {
			t.Fatal("an interrupted run succeeded")
		}
		if err := os.Remove(filepath.Join(e.o.Workspace, "started")); err != nil {
			t.Fatal(err)
		}
		e.wantRecord(Result{State: Running, Commit: v.Commit, Runs: n})
	}
	ran, err := e.s.Run(t.Context(), e.version("c4", "echo ran >> setup.log\n", 0o644), nil)
	if ran || err == nil || !strings.Contains(err.Error(), "setup.sh was interrupted 3 times") || e.file("setup.log") != "ran\nran\nran\n" {
		t.Fatalf("ran %v, %v; setup.log is %q", ran, err, e.file("setup.log"))
	}
	e.wantRecord(Result{State: Failed, Commit: "c4", Error: err.Error(), Runs: 4})
}

func TestALinkOutOfTheVersionDoesNotRun(t *testing.T) {
	e := newEnv(t)
	outside := filepath.Join(t.TempDir(), "setup.sh")
	if err := os.WriteFile(outside, []byte("echo outside > setup.log\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	v := &directory.Version{Commit: "c1", Dir: t.TempDir(), Setup: "setup.sh"}
	if err := os.Symlink(outside, filepath.Join(v.Dir, v.Setup)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Run(t.Context(), v, nil); err == nil || e.file("setup.log") != "" {
		t.Fatalf("a file outside the version ran: %v", err)
	}
}

func TestSetupThatCannotBeRecordedDoesNotRun(t *testing.T) {
	e := newEnv(t)
	if err := os.MkdirAll(filepath.Join(e.o.Record, "in the way"), 0o755); err != nil {
		t.Fatal(err)
	}
	if ran, err := e.s.Run(t.Context(), e.version("c1", "echo ran > setup.log\n", 0o644), nil); ran || err == nil || e.file("setup.log") != "" || e.s.Due() {
		t.Fatalf("ran %v, %v; due %v", ran, err, e.s.Due())
	}
}
