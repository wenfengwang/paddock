// SPDX-License-Identifier: Apache-2.0

package local

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/harness/core"
)

// outlives is a child that leaves a file if it is still there when released has been called.
const outlives = `(printf started; for i in {1..6000}; do [[ -e go ]] && break; sleep 0.01; done; touch leaked) &`

func released(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(350 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "leaked")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("child survived cancellation")
	}
}

func waitForOutput(t *testing.T, shell core.Shell, want string) {
	t.Helper()
	deadline := time.After(time.Minute)
	for {
		out := shell.Output()
		if out.Text == want && out.TotalBytes == int64(len(want)) && !out.Truncated {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("waiting for %q, got %+v", want, out)
		case <-shell.Done():
			t.Fatalf("shell ended early: %+v", shell.Output())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestShellLiveOutputAndResult(t *testing.T) {
	dir := t.TempDir()
	const command = `printf x >> launches; printf stdout; printf stderr >&2; while [[ ! -f release ]]; do sleep 0.01; done; printf end; exit 7`
	shell, err := New(dir, nil).StartShell(t.Context(), json.RawMessage(`{"command":"`+command+`"}`), true)
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Cancel()
	if shell.Background() || shell.Command() != command {
		t.Fatalf("unexpected shell: %q, background %v", shell.Command(), shell.Background())
	}
	waitForOutput(t, shell, "stdoutstderr")
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-shell.Done()
	shell.Cancel()
	for range 2 {
		text, code, err := shell.Result()
		if err == nil || code == nil || *code != 7 || text != "stdoutstderrend" || shell.Output().Text != text {
			t.Fatalf("result: %q, %v, %v", text, code, err)
		}
		*code = 42
	}
	if b, err := os.ReadFile(filepath.Join(dir, "launches")); err != nil || string(b) != "x" {
		t.Fatalf("command did not run exactly once: %q, %v", b, err)
	}
}

func TestShellBackgroundTailAndForegroundPrefix(t *testing.T) {
	shell, err := New(t.TempDir(), nil).StartShell(t.Context(), json.RawMessage(`{"command":"printf 'head%80000s' ''; printf 'é%.0s' {1..5000}; printf z >&2","run_in_background":true,"timeout":86400000}`), true)
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Cancel()
	if !shell.Background() {
		t.Fatal("lost run_in_background")
	}
	<-shell.Done()
	text, code, err := shell.Result()
	if err != nil || code == nil || *code != 0 || !strings.HasPrefix(text, "head") || !strings.HasSuffix(text, "[output truncated]") || len(text) > maxOutput {
		t.Fatalf("foreground result: %d bytes, %v, %v", len(text), code, err)
	}
	out := shell.Output()
	if !out.Truncated || out.TotalBytes != 90005 || out.Text != strings.Repeat("é", 4095)+"z" {
		t.Fatalf("tail: %d bytes, total %d, truncated %v", len(out.Text), out.TotalBytes, out.Truncated)
	}
}

func TestShellCancel(t *testing.T) {
	for _, source := range []string{"shell", "context"} {
		t.Run(source, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			command := outlives
			if source == "shell" {
				command += " wait"
			}
			shell, err := New(dir, nil).StartShell(ctx, json.RawMessage(`{"command":"`+command+`","run_in_background":true}`), true)
			if err != nil {
				t.Fatal(err)
			}
			waitForOutput(t, shell, "started")
			if source == "shell" {
				shell.Cancel()
				shell.Cancel()
			} else {
				cancel()
			}
			<-shell.Done()
			text, code, err := shell.Result()
			if text != "started" || code != nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled: %q, %v, %v", text, code, err)
			}
			released(t, dir)
		})
	}
}

func TestShellNoExitCodeOnSignal(t *testing.T) {
	shell, err := New(t.TempDir(), nil).StartShell(t.Context(), json.RawMessage(`{"command":"kill -TERM $$"}`), true)
	if err != nil {
		t.Fatal(err)
	}
	<-shell.Done()
	if _, code, err := shell.Result(); err == nil || code != nil {
		t.Fatalf("signal reported an exit code: %v, %v", code, err)
	}
}

func TestBackgroundShellUsesOnlyProvidedEnvironment(t *testing.T) {
	dir := t.TempDir()
	for _, env := range [][]string{nil, {"TOOL_TEST=explicit"}} {
		sh, err := New(dir, env).StartShell(t.Context(), json.RawMessage(`{"command":"printf x >> launches; printf '%s' \"${HOME+x}$TOOL_TEST\"","run_in_background":true}`), true)
		if err != nil {
			t.Fatal(err)
		}
		want := ""
		if env != nil {
			want = "explicit"
		}
		for range 2 {
			if text, _, err := sh.Result(); err != nil || text != want {
				t.Fatalf("unexpected shell environment: %q, %v", text, err)
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "launches")); err != nil || string(b) != "xx" {
		t.Fatalf("expected each shell to run once: %q, %v", b, err)
	}
}

func TestShellRejectedBeforeLaunch(t *testing.T) {
	dir := t.TempDir()
	set := New(dir, nil)
	for _, args := range []string{
		`{"command":"touch bad","run_in_background":"true"}`,
		`{"command":"touch bad","run_in_background":null}`,
		`{"command":"touch bad","timeout":600001}`,
		`{"command":"touch bad","run_in_background":true,"timeout":86400001}`,
	} {
		if shell, err := set.StartShell(t.Context(), json.RawMessage(args), true); err == nil {
			shell.Cancel()
			t.Fatalf("accepted %s", args)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := set.StartShell(ctx, json.RawMessage(`{"command":"touch bad"}`), true); !errors.Is(err, context.Canceled) {
		t.Fatalf("startup after context canceled: %v", err)
	}
	reject(t, set, "Bash", `{"command":"touch bad","run_in_background":true}`)
	for _, def := range set.Definitions(true) {
		if strings.Contains(def.Description, "run_in_background") || strings.Contains(string(def.Parameters), "run_in_background") {
			t.Fatalf("offered background in foreground-only definition: %+v", def)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "bad")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rejected command ran")
	}
}
