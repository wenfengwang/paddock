// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon"
)

func build(t *testing.T) string { return buildRelease(t, "9.8.7") }

func buildRelease(t *testing.T, version string, flags ...string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "paddockd")
	args := append([]string{"build", "-ldflags", "-X main.version=" + version, "-o", bin}, flags...)
	cmd := exec.Command("go", append(args, ".")...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build paddockd: %v\n%s", err, out)
	}
	return bin
}

func TestSubcommands(t *testing.T) {
	bin := build(t)
	out, err := exec.Command(bin, "version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "9.8.7" {
		t.Errorf("paddockd version = %q, %v; want 9.8.7", out, err)
	}
	const model = "test-model"
	const token = "fake-native-model-token"
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("native open made a model request")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer endpoint.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	child := exec.CommandContext(ctx, bin, "native")
	child.Dir = t.TempDir()
	child.Env = []string{"HOME=" + t.TempDir(), "PADDOCK_MODEL_TOKEN=" + token}
	var output, stderr strings.Builder
	child.Stderr = &stderr
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(in).Encode(map[string]any{
		"id": "hello", "op": "open",
		"config": map[string]string{
			"model": model, "baseUrl": endpoint.URL, "dir": child.Dir, "permissionMode": "bypass",
		},
	}); err != nil {
		t.Error(err)
	}
	var reply struct {
		ID       string `json:"id"`
		Error    string `json:"error"`
		Snapshot *struct {
			Model          string `json:"model"`
			ConversationID string `json:"conversationId"`
		} `json:"snapshot"`
	}
	decodeErr := json.NewDecoder(io.TeeReader(stdout, &output)).Decode(&reply)
	in.Close()
	if _, err := io.Copy(&output, stdout); err != nil {
		t.Error(err)
	}
	if err := child.Wait(); err != nil {
		t.Errorf("native exit: %v", err)
	}
	if strings.Contains(output.String(), token) || strings.Contains(stderr.String(), token) {
		t.Error("native worker printed the model token")
	} else if decodeErr != nil || reply.ID != "hello" || reply.Error != "" {
		t.Errorf("native handshake: id=%q error=%q, %v", reply.ID, reply.Error, decodeErr)
	} else if reply.Snapshot == nil || reply.Snapshot.Model != model || reply.Snapshot.ConversationID != "" {
		t.Errorf("native snapshot = %+v, want model %q and no conversation", reply.Snapshot, model)
	}
	for _, args := range [][]string{{"native", "extra"}, {"run"}, {"ensure"}, {"mcp"}, {"fs", "list", "/"}, {"--version"}, {"supervise", "--sandbox-ms=1"}, {"supervise", "--wake=0"}, {"restart", "--sandbox-ms=1"}} {
		var ee *exec.ExitError
		if err := exec.Command(bin, args...).Run(); !errors.As(err, &ee) || ee.ExitCode() != 2 {
			t.Errorf("paddockd %v: %v, want exit 2", args, err)
		}
	}
}

// supervised is a sandbox whose supervisor, once it is started, runs until the test ends. The function answers what
// paddockd supervise prints there.
func supervised(t *testing.T, bin string, env ...string) (daemon.Paths, func(args ...string) string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths := daemon.Paths{Root: root}
	t.Cleanup(func() {
		data, _ := os.ReadFile(filepath.Join(paths.RunDir(), "supervisor.lock"))
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid > 0 {
			syscall.Kill(pid, syscall.SIGTERM)
			for end := time.Now().Add(time.Minute); syscall.Kill(pid, 0) == nil && time.Now().Before(end); {
				time.Sleep(25 * time.Millisecond)
			}
		}
	})
	return paths, func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, append([]string{"supervise"}, args...)...)
		cmd.Env = append(append(os.Environ(), "PADDOCK_ROOT="+root, "PADDOCK_SANDBOX_ADDR=127.0.0.1:0"), env...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("supervise %v: %v", args, err)
		}
		return string(out)
	}
}

func TestSuperviseIsIdempotentAndSwapsTheWake(t *testing.T) {
	paths, supervise := supervised(t, build(t))
	if out := supervise("--wake=4"); out != "wake=0\nsupervisor started\n" {
		t.Fatalf("first supervise: %q", out)
	}
	deadline := time.Now().Add(time.Minute)
	for {
		data, _ := os.ReadFile(filepath.Join(paths.RunDir(), "supervisor.lock"))
		if strings.TrimSpace(string(data)) != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no supervisor took the lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if out := supervise("--wake=5"); out != "wake=4\nsupervisor already running\n" {
		t.Fatalf("second supervise: %q", out)
	}
	if out := supervise(); out != "supervisor already running\n" {
		t.Fatalf("third supervise: %q", out)
	}
	if data, _ := os.ReadFile(paths.WakeFile()); !strings.HasPrefix(string(data), "5 ") {
		t.Fatalf("wake file %q", data)
	}
}
