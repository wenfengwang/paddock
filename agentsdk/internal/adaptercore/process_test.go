// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/types"
)

func TestProcessLines(t *testing.T) {
	lines := make(chan string)
	p, err := Start(Command{
		Name:   "echo",
		Path:   "/bin/sh",
		Args:   []string{"-c", `while read -r l; do echo "$l"; done; echo bye >&2; exit 3`},
		OnLine: func(line []byte) { lines <- string(line) },
	})
	if err != nil {
		t.Fatal(err)
	}
	p.Send(map[string]int{"a": 1})
	p.Send("plain")
	if p.Err() != nil {
		t.Fatal("Err before exit")
	}
	for _, want := range []string{`{"a":1}`, `"plain"`} {
		if got := <-lines; got != want {
			t.Fatalf("line = %s, want %s", got, want)
		}
	}
	p.Close()
	if err := p.Err(); err == nil || err.Error() != "echo ended: exit status 3\nbye" {
		t.Fatalf("Err = %v", err)
	}
}

func TestCloseKillsAProcessThatIgnoresStdin(t *testing.T) {
	p, err := Start(Command{Path: "/bin/sh", Args: []string{"-c", "trap '' TERM; exec sleep 300"}, Grace: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { p.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("Close did not end the process")
	}
	if !p.Killed() || !strings.Contains(p.Err().Error(), "killed") {
		t.Fatalf("Err = %v", p.Err())
	}
}

func TestCloseWaitsForAChildThatStillWrites(t *testing.T) {
	file := filepath.Join(t.TempDir(), "written")
	p, err := Start(Command{Path: "/bin/sh", Args: []string{"-c", `(sleep 0.3; echo late > "$0") & read -r _`, file}})
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
	if got, err := os.ReadFile(file); err != nil || string(got) != "late\n" {
		t.Fatalf("when Close returned the child had written %q, %v", got, err)
	}
}

func TestKill(t *testing.T) {
	p, err := Start(Command{Path: "/bin/sleep", Args: []string{"300"}})
	if err != nil {
		t.Fatal(err)
	}
	p.Kill()
	select {
	case <-p.Done():
	case <-time.After(time.Minute):
		t.Fatal("Kill did not end the process")
	}
	if !p.Killed() {
		t.Fatal("Killed is false after Kill")
	}
}

func TestStartFails(t *testing.T) {
	if _, err := Start(Command{Name: "nothing", Path: "/nonexistent/binary"}); err == nil || !strings.HasPrefix(err.Error(), "nothing: start") {
		t.Fatalf("Start = %v", err)
	}
}

func TestACommandHasAGroupOfItsOwn(t *testing.T) {
	out, err := Command{Path: "/bin/sh", Args: []string{"-c", "/bin/ps -o pgid= -p $$"}}.Output(t.Context())
	if group, _ := strconv.Atoi(strings.TrimSpace(string(out))); err != nil || group == 0 || group == syscall.Getpgrp() {
		t.Errorf("the command is in the group %q, and this process is in %d: %v", out, syscall.Getpgrp(), err)
	}
}

func waitExit(t *testing.T, c Command) *Process {
	t.Helper()
	p, err := Start(c)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
	case <-time.After(time.Minute):
		t.Fatal("the process did not exit")
	}
	return p
}

func TestExitError(t *testing.T) {
	p := waitExit(t, Command{Name: "Claude Code", Path: "/bin/sh", Args: []string{"-c", `printf 'first\n\033[31mlast line\033[0m\n' >&2; exit 3`}})
	got := p.ExitError()
	want := "Claude Code ended: exit status 3\nfirst\n\033[31mlast line\033[0m"
	if got.Type != types.ErrorHarnessFailed || got.Message != want || got.HTTPStatus != nil {
		t.Errorf("ExitError = %+v, want harness_failed with %q", got, want)
	}
	var typed *types.TurnError
	if !errors.As(p.Err(), &typed) || *typed != *got {
		t.Errorf("Err = %#v, want %+v", p.Err(), got)
	}

	p = waitExit(t, Command{Name: "Codex", Path: "/bin/sh", Args: []string{"-c", "kill -KILL $$"}})
	if got := p.ExitError().Message; got != "Codex ended: signal: killed" {
		t.Errorf("ExitError of a killed process = %q", got)
	}

	p = waitExit(t, Command{Name: "Pi", Path: "/bin/sh", Args: []string{"-c", "exit 0"}})
	if got := p.ExitError().Message; got != "Pi ended: exit status 0" {
		t.Errorf("ExitError of a process without error output = %q", got)
	}
}

func TestExitErrorKeepsTheLastLines(t *testing.T) {
	say := func(script string, redact func(string) string) string {
		t.Helper()
		p := waitExit(t, Command{Name: "Pi", Path: "/bin/sh", Args: []string{"-c", script + "; exit 1"}, Redact: redact})
		text, ok := strings.CutPrefix(p.ExitError().Message, "Pi ended: exit status 1\n")
		if !ok || len(text) > 2048 {
			t.Fatalf("ExitError = %q", p.ExitError().Message)
		}
		return text
	}
	text := say(`i=0; while [ $i -lt 3000 ]; do echo "line $i" >&2; i=$((i+1)); done`, nil)
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] != "line 2999" || lines[1] != fmt.Sprintf("line %d", 3001-len(lines)) || len(text) != 2048 {
		t.Errorf("the last lines = %q … %q, %d bytes", lines[1], lines[len(lines)-1], len(text))
	}
	if text := say(`printf '%05000d\303\251' 7 >&2`, nil); len(text) != 2048 || !strings.HasSuffix(text, "07é") {
		t.Errorf("one long line ends with %q, %d bytes", text[len(text)-5:], len(text))
	}
	const secret = "-----BEGIN KEY-----\nc2VjcmV0\n-----END KEY-----"
	hide := func(s string) string { return strings.ReplaceAll(s, secret, "[redacted]") }
	text = say(`printf -- '-----BEGIN KEY-----\nc2VjcmV0\n-----END KEY-----%02010d' 7 >&2`, hide)
	if strings.Contains(text, "END KEY") || !strings.HasPrefix(text, "[redacted]000") {
		t.Errorf("a secret at the cut: %q", text[:40])
	}
}
