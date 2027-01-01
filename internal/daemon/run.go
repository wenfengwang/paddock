// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/wenfengwang/paddock/internal/atomicfile"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/setup"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

const (
	ToolAddr    = "127.0.0.1:7781"
	ToolAddrEnv = "PADDOCK_TOOL_ADDR"
)

// RunConfig is what a daemon in a sandbox gets. Run fills in the fields of Config that follow from the paths.
type RunConfig struct {
	Config
	Paths    Paths
	Binary   string
	ToolAddr string
	Restart  <-chan os.Signal
}

func Run(ctx context.Context, c RunConfig) error {
	p := c.Paths
	for _, dir := range []string{p.Workspace(), p.Sessions(), p.Memory()} {
		if err := c.User.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("daemon: %w", err)
		}
	}
	if err := os.MkdirAll(p.RunDir(), 0o755); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	key, err := toolKey(p.ToolKey())
	if err != nil {
		return err
	}
	tools, err := net.Listen("tcp", cmp.Or(c.ToolAddr, ToolAddr))
	if err != nil {
		return fmt.Errorf("daemon: the tool server: %w", err)
	}
	defer tools.Close()
	holds, err := ListenUnix(p.PlatformSocket())
	if err == nil {
		defer holds.Close()
		err = c.User.Chown(p.PlatformSocket())
	}
	if err != nil {
		return fmt.Errorf("daemon: the hold socket: %w", err)
	}
	script, err := setup.Open(setup.Options{Record: p.SetupRecord(), Workspace: p.Workspace(), User: c.User})
	if err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	cfg := c.Config
	cfg.Root, cfg.UserHome, cfg.Workspace = p.join(), p.UserHome(), p.Workspace()
	cfg.HomeRoot, cfg.Memory = p.Sessions(), p.Memory()
	cfg.Tools, cfg.ToolKey, cfg.Holds = tools, key, holds
	cfg.SecretEnv, cfg.GitCredential = secretenv.Path(p.Root), c.Binary
	cfg.Setup = script
	cfg.Install = func(ctx context.Context, rel *linkv1.DaemonRelease) (func() error, error) {
		return installRelease(ctx, p, rel)
	}
	cfg.Directory = directory.New(directory.Options{AgentID: c.AgentID, Copy: p.PaddockHome(), Dir: p.AgentDir(),
		Hook: c.Binary, User: c.User, Gateway: c.Gateway, Functions: c.Functions,
		GitRuns: func() bool { return gitRuns(p, os.Getppid()) }, Log: c.Log})
	d := New(cfg)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.Restart:
				d.Restart()
			}
		}
	}()
	return d.Run(ctx)
}

// ListenUnix takes the place of a socket that a process left when it was killed.
func ListenUnix(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return net.Listen("unix", path)
}

func ExitCode(err error) int {
	switch {
	case errors.Is(err, ErrRestart):
		return ExitRestart
	case errors.Is(err, ErrUpdate):
		return ExitUpdate
	case errors.Is(err, ErrUnheard):
		return ExitUnheard
	}
	return ExitCrash
}

const toolKeySize = 32

func toolKey(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		if key, err := hex.DecodeString(strings.TrimSpace(string(data))); err == nil && len(key) == toolKeySize {
			return key, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("daemon: read the tool key: %w", err)
	}
	key := make([]byte, toolKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("daemon: the tool key: %w", err)
	}
	if err := atomicfile.Write(path, strings.NewReader(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("daemon: write the tool key: %w", err)
	}
	return key, nil
}
