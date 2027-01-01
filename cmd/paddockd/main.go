// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	"github.com/wenfengwang/paddock/internal/platform/logging"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/sandboxsvc"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

var version = "0.0.0-dev"

const name = "paddockd"

var errUsage = errors.New("usage: paddockd [supervise [--wake=N] | restart [--wake=N] | sandbox | git-credential | git-hook | version]")

func main() {
	paths := daemon.Paths{Root: envOr("PADDOCK_ROOT", "/"), Socket: os.Getenv("PADDOCK_PLATFORM_SOCKET")}
	err := run(paths, os.Args[1:])
	if err == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
	if errors.Is(err, errUsage) {
		os.Exit(2)
	}
	os.Exit(daemon.ExitCode(err))
}

func run(paths daemon.Paths, args []string) error {
	if len(args) == 0 {
		return runDaemon(paths)
	}
	command, args := args[0], args[1:]
	switch command {
	case "supervise", "restart":
		return superviseCommand(paths, args, command == "restart")
	case secretenv.GitCredentialCommand:
		return secretenv.GitCredential(args, os.Getenv, os.Stdin, os.Stdout)
	case directory.HookCommand:
		os.Exit(directory.RunHook(args, os.Stdin, os.Stderr))
	case "version":
		fmt.Println(version)
		return nil
	}
	if len(args) > 0 {
		return errUsage
	}
	switch command {
	case daemon.NativeCommand:
		return daemon.RunNative()
	case "sandbox":
		return sandbox(paths)
	}
	return errUsage
}

func self(paths daemon.Paths) string {
	bin := paths.CurrentBinary()
	if _, err := os.Stat(bin); err != nil {
		bin, _ = os.Executable()
	}
	return bin
}

func superviseCommand(paths daemon.Paths, args []string, restart bool) error {
	fs := flag.NewFlagSet("supervise", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	wake := fs.Int64("wake", -1, "the runtime's wake number")
	inherits := fs.Bool(daemon.InheritsLock, false, "be the supervisor, with the lock that is file 3")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || *wake == 0 || *wake < -1 {
		return errUsage
	}
	if *inherits {
		return supervise(paths)
	}
	if *wake > 0 {
		id := os.Getenv(sandboxlayout.WakeIDEnv)
		os.Unsetenv(sandboxlayout.WakeIDEnv)
		found, err := daemon.SwapWake(paths, *wake, id)
		if err != nil {
			return err
		}
		fmt.Printf("wake=%d\n", found)
	}
	said, err := daemon.StartSupervisor(paths, self(paths), restart)
	if err == nil {
		fmt.Println(said)
	}
	return err
}

func supervise(paths daemon.Paths) error {
	log := logging.New(logTo(paths.SupervisorLogFile()), name+"-supervisor", slog.LevelInfo)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	restart := make(chan os.Signal, 1)
	signal.Notify(restart, syscall.SIGHUP)
	defer daemon.SupervisorLock().Close()
	user, err := account.Sandbox(paths.Root, paths.UserHome())
	if err == nil {
		err = daemon.Supervise(ctx, daemon.SupervisorConfig{Paths: paths, User: user, Log: log}, restart)
	}
	if err != nil {
		log.Error("supervisor failed", "err", err)
	}
	return err
}

func sandbox(paths daemon.Paths) error {
	log := logging.New(logTo(paths.SandboxLogFile()), name+"-sandbox", slog.LevelInfo)
	err := serveSandbox(paths, log)
	if err != nil {
		log.Error("sandbox service", "err", err)
	}
	return err
}

func serveSandbox(paths daemon.Paths, log *slog.Logger) error {
	lock, err := daemon.SandboxLock(paths)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := loadEnvFile(paths.DaemonEnv()); err != nil {
		return err
	}
	agentID := os.Getenv("PADDOCK_AGENT_ID")
	if agentID == "" {
		return errors.New("PADDOCK_AGENT_ID is required")
	}
	ln, err := listen(envOr(sandboxlayout.ServiceAddrEnv, net.JoinHostPort("", strconv.Itoa(sandboxlayout.ServicePort))))
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	holds := holdreport.NewClient(paths.PlatformSocket(), clock.Real())
	go holds.Run(ctx)
	svc, err := sandboxsvc.New(sandboxsvc.Config{Root: paths.Root, Workspace: paths.Workspace(), Holds: holds, Log: log})
	if err != nil {
		return err
	}
	update := make(chan os.Signal, 1)
	signal.Notify(update, syscall.SIGHUP)
	go func() {
		<-update
		svc.Idle()
		log.Info("sandbox service idle; ending for an update")
		stop()
	}()
	log.Info("sandbox service started", "addr", ln.Addr().String(), "version", version)
	return svc.Serve(ctx, ln, sandboxsvc.CredentialCheck(paths.RuntimeKeys(), agentID, time.Now))
}

func listen(addr string) (net.Listener, error) {
	if path, ok := strings.CutPrefix(addr, "unix://"); ok {
		return daemon.ListenUnix(path)
	}
	return net.Listen("tcp", addr)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadEnvFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for line := range strings.Lines(string(data)) {
		k, v, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		if _, set := os.LookupEnv(k); ok && !set {
			os.Setenv(k, v)
		}
	}
	return nil
}

// logTo makes the file itself: one that lumberjack makes can only be read by its owner, and one that is there keeps its
// mode.
func logTo(path string) io.Writer {
	os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		return os.Stderr
	}
	f.Close()
	return &lumberjack.Logger{Filename: path, MaxSize: 10, MaxBackups: 3}
}
