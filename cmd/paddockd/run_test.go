// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestRunDaemon(t *testing.T) {
	root := t.TempDir()
	sock, err := os.MkdirTemp("", "pdk")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sock)
	paths := daemon.Paths{Root: root, Socket: filepath.Join(sock, "paddockd.sock")}
	gw := fakegateway.New(t, "agt_run")
	gw.SetDirectory(map[string]string{"paddock.yaml": "config: {}\n"})
	gwLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gw.Serve(gwLn)

	saved := os.Environ()
	t.Cleanup(func() {
		os.Clearenv()
		for _, kv := range saved {
			k, v, _ := strings.Cut(kv, "=")
			os.Setenv(k, v)
		}
	})
	t.Setenv("PADDOCK_AGENT_ID", "agt_run")
	t.Setenv("PADDOCK_GATEWAY_ADDR", gwLn.Addr().String())
	t.Setenv(daemon.ToolAddrEnv, "127.0.0.1:0")
	t.Setenv(daemon.StartEnv, "START_UPDATE")
	t.Setenv(daemon.PreviousVersionEnv, "0.0.9")
	t.Setenv("PADDOCK_LOG_LEVEL", "debug")
	defaultLog := slog.Default()
	t.Cleanup(func() { slog.SetDefault(defaultLog) })

	t.Cleanup(func() {
		if t.Failed() {
			data, _ := os.ReadFile(paths.DaemonLogFile())
			t.Logf("paddockd.log:\n%s", data)
		}
	})
	code := make(chan int, 1)
	go func() { code <- daemon.ExitCode(runDaemon(paths)) }()
	gw.Wait(func() bool {
		b, _ := os.ReadFile(filepath.Join(paths.PaddockHome(), "paddock.yaml"))
		return string(b) == "config: {}\n"
	})
	h := gw.Hellos()[0]
	for _, k := range []string{"PADDOCK_AGENT_ID", "PADDOCK_GATEWAY_ADDR", "PADDOCK_LOG_LEVEL", daemon.ToolAddrEnv, daemon.StartEnv} {
		if v, ok := os.LookupEnv(k); ok {
			t.Errorf("%s=%s is still in the environment the harnesses start from", k, v)
		}
	}
	if h.GetStart() != linkv1.Start_START_UPDATE || h.GetPreviousVersion() != "0.0.9" || h.GetDaemonVersion() != version {
		t.Errorf("Hello = %v, want the supervisor's start reason and previous version", h)
	}

	syscall.Kill(os.Getpid(), syscall.SIGHUP)
	select {
	case c := <-code:
		if c != daemon.ExitRestart {
			t.Fatalf("paddockd exited %d after SIGHUP, want the planned-restart code %d", c, daemon.ExitRestart)
		}
	case <-time.After(time.Minute):
		t.Fatal("paddockd did not exit after SIGHUP")
	}
	if !slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		t.Error("paddockd did not log at PADDOCK_LOG_LEVEL=debug")
	}
}

func TestRunDaemonRefusesUnknownLogLevel(t *testing.T) {
	sock, err := os.MkdirTemp("", "pdk")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sock)
	paths := daemon.Paths{Root: t.TempDir(), Socket: filepath.Join(sock, "paddockd.sock")}
	t.Setenv("PADDOCK_LOG_LEVEL", "loud")
	if code := daemon.ExitCode(runDaemon(paths)); code != daemon.ExitCrash {
		t.Fatalf("runDaemon = %d with PADDOCK_LOG_LEVEL=loud, want %d", code, daemon.ExitCrash)
	}
	if _, err := os.Stat(paths.DaemonLogFile()); err == nil {
		t.Error("paddockd opened its log before refusing the level")
	}
}

func TestALogGoesOnAndCanBeReadByAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log", "paddockd.log")
	for _, line := range []string{"one\n", "two\n"} {
		if _, err := logTo(path).Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(path)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 || string(data) != "one\ntwo\n" {
		t.Fatalf("the log is %q, %v, %v", data, info, err)
	}
}
