// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"

	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/functions"
	"github.com/wenfengwang/paddock/internal/platform/logging"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

var openHarness daemon.OpenFunc

func runDaemon(paths daemon.Paths) (err error) {
	lock, err := daemon.DaemonLock(paths)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := loadEnvFile(paths.DaemonEnv()); err != nil {
		return err
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(cmp.Or(os.Getenv("PADDOCK_LOG_LEVEL"), "info"))); err != nil {
		return fmt.Errorf("PADDOCK_LOG_LEVEL: %w", err)
	}
	log := logging.New(logTo(paths.DaemonLogFile()), name, level)
	slog.SetDefault(log)
	agentID, gatewayAddr := os.Getenv("PADDOCK_AGENT_ID"), os.Getenv("PADDOCK_GATEWAY_ADDR")
	ctx, stop := signal.NotifyContext(logging.WithAgentID(context.Background(), agentID), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	defer func() { log.InfoContext(ctx, "exiting", "code", daemon.ExitCode(err), "reason", fmt.Sprint(err)) }()

	if agentID == "" || gatewayAddr == "" {
		return errors.New("PADDOCK_AGENT_ID and PADDOCK_GATEWAY_ADDR are required")
	}
	start := linkv1.Start(linkv1.Start_value[os.Getenv(daemon.StartEnv)])
	if start == linkv1.Start_START_UNSPECIFIED {
		return fmt.Errorf("%s=%s is not a start reason", daemon.StartEnv, os.Getenv(daemon.StartEnv))
	}
	previous, toolAddr := os.Getenv(daemon.PreviousVersionEnv), os.Getenv(daemon.ToolAddrEnv)
	if err := daemon.RestrictEnv(); err != nil {
		return fmt.Errorf("restrict the environment: %w", err)
	}
	user, err := account.Sandbox(paths.Root, paths.UserHome())
	if err != nil {
		return err
	}
	gwConn, err := newRedialConn(func() (*grpc.ClientConn, error) {
		return dial(gatewayAddr, credential{paths, signedtoken.AudienceGateway})
	}, log)
	if err != nil {
		return err
	}
	defer gwConn.Close()

	restart, resumed, redialed := make(chan os.Signal, 1), make(chan os.Signal, 1), make(chan struct{}, 1)
	signal.Notify(restart, syscall.SIGHUP)
	defer signal.Stop(restart)
	signal.Notify(resumed, syscall.SIGCONT)
	defer func() { signal.Stop(resumed); close(resumed) }()
	go func() {
		for range resumed {
			gwConn.redial(gwConn.current(), "the sandbox was resumed")
			select {
			case redialed <- struct{}{}:
			default:
			}
		}
	}()
	log.InfoContext(ctx, "started", "version", version, "start", start.String(), "gateway_addr", gatewayAddr)
	gateway := linkv1.NewDaemonGatewayClient(gwConn)
	inbox := functions.New(functions.Options{
		Gateway: gateway, User: user, Home: paths.UserHome(), Dir: paths.Functions(), State: paths.InboxState(),
		Env: os.Environ(), Secrets: secretenv.Path(paths.Root), GitCredential: self(paths), Log: log,
	})
	defer inbox.Close()
	return daemon.Run(ctx, daemon.RunConfig{
		Paths: paths, Binary: self(paths), ToolAddr: toolAddr, Restart: restart,
		Config: daemon.Config{
			AgentID: agentID, Version: version, Start: start, PreviousVersion: previous,
			Gateway: gateway, Redialed: redialed, ModelCredential: credential{paths, signedtoken.AudienceModels},
			User: user, Functions: inbox, Open: openHarness, Log: log,
		},
	})
}
