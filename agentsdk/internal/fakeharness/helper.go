// SPDX-License-Identifier: Apache-2.0

package fakeharness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

const cmdPackage = "go.paddockai.dev/agentsdk/internal/fakeharness/cmd/fakeharness"

func Build(dir string) error {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return fmt.Errorf("fakeharness: find go: %w", err)
	}
	claude := filepath.Join(dir, "claude")
	cmd := exec.Command(goBin, "build", "-o", claude, cmdPackage)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("fakeharness: build: %w\n%s", err, out)
	}
	data, err := os.ReadFile(claude)
	if err != nil {
		return fmt.Errorf("fakeharness: copy: %w", err)
	}
	for _, name := range []string{"codex", "pi", RefHarness} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
			return fmt.Errorf("fakeharness: copy: %w", err)
		}
	}
	return nil
}

func Use(t testing.TB, binDir string, s Script) State {
	t.Helper()
	if s.StateDir == "" {
		s.StateDir = t.TempDir()
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		t.Fatalf("fakeharness: encode script: %v", err)
	}
	path := filepath.Join(t.TempDir(), "script.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("fakeharness: write script: %v", err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv(EnvScript, path)
	return State{Dir: s.StateDir}
}

func Current() (State, bool) {
	path := os.Getenv(EnvScript)
	if path == "" {
		return State{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return State{}, false
	}
	var s Script
	if json.Unmarshal(data, &s) != nil || s.StateDir == "" {
		return State{}, false
	}
	return State{Dir: s.StateDir}, true
}

// Process returns a function that says whether the processes that live now have ended.
func Process(t *testing.T) (gone func() bool) {
	t.Helper()
	s, ok := Current()
	if !ok {
		t.Fatal("fakeharness: no script in use")
	}
	pids := s.LivePIDs(t)
	return func() bool { return len(livePIDs(pids)) == 0 }
}

func WriteTraffic(t testing.TB, path string, lines []TrafficLine) {
	t.Helper()
	var buf bytes.Buffer
	for _, l := range lines {
		data, err := json.Marshal(l)
		if err != nil {
			t.Fatalf("fakeharness: encode traffic: %v", err)
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("fakeharness: write traffic: %v", err)
	}
}

func ReadTraffic(path string) ([]TrafficLine, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("fakeharness: read traffic: %w", err)
	}
	var out []TrafficLine
	for i, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var tl TrafficLine
		if err := json.Unmarshal(line, &tl); err != nil {
			return nil, fmt.Errorf("fakeharness: %s line %d: %w", path, i+1, err)
		}
		if tl.Dir != DirSend && tl.Dir != DirRecv && tl.Dir != DirFile {
			return nil, fmt.Errorf("fakeharness: %s line %d: unknown dir %q", path, i+1, tl.Dir)
		}
		out = append(out, tl)
	}
	return out, nil
}

type State struct {
	Dir string
}

func (s State) Invocations(t testing.TB) int {
	t.Helper()
	return len(s.PIDs(t))
}

func (s State) PIDs(t testing.TB) []int {
	t.Helper()
	return s.readPIDs(t, "pids")
}

func (s State) readPIDs(t testing.TB, name string) []int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.Dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("fakeharness: read %s: %v", name, err)
	}
	var out []int
	for _, f := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatalf("fakeharness: parse %s: %v", name, err)
		}
		out = append(out, pid)
	}
	return out
}

func (s State) LivePIDs(t testing.TB) []int {
	t.Helper()
	return livePIDs(s.PIDs(t))
}

func livePIDs(pids []int) []int {
	var out []int
	for _, pid := range pids {
		if err := syscall.Kill(pid, 0); (err == nil || errors.Is(err, syscall.EPERM)) && !zombie(pid) {
			out = append(out, pid)
		}
	}
	return out
}

func zombie(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(stat, ')')
	return i >= 0 && bytes.HasPrefix(stat[i+1:], []byte(" Z"))
}

func (s State) Info(t testing.TB, n int) Info {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.Dir, fmt.Sprintf("info-%d.json", n)))
	if err != nil {
		t.Fatalf("fakeharness: read info of invocation %d: %v", n, err)
	}
	var info Info
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatalf("fakeharness: parse info of invocation %d: %v", n, err)
	}
	return info
}

func (s State) Received(t testing.TB, n int) []json.RawMessage {
	t.Helper()
	f, err := os.Open(filepath.Join(s.Dir, fmt.Sprintf("received-%d.jsonl", n)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("fakeharness: read received lines: %v", err)
	}
	defer f.Close()
	var out []json.RawMessage
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		out = append(out, json.RawMessage(append([]byte(nil), sc.Bytes()...)))
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("fakeharness: read received lines: %v", err)
	}
	return out
}
