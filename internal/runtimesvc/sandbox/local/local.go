// SPDX-License-Identifier: AGPL-3.0-only

package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/proctree"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const (
	Image        = "local"
	IDPrefix     = "local-"
	recordFile   = "sandbox.json"
	runWaitDelay = 2 * time.Second
)

var daemonLink = strings.TrimPrefix(sandboxlayout.CurrentBinary, "/")

var locks = []string{sandboxlayout.SupervisorLock, sandboxlayout.DaemonLock, sandboxlayout.SandboxLock}

var layout = []string{
	sandboxlayout.Workspace,
	sandboxlayout.Sessions,
	sandboxlayout.LogDir,
	sandboxlayout.RunDir,
	sandboxlayout.ConfigDir,
	sandboxlayout.CurrentDir,
}

type Config struct {
	Home     string
	Daemon   string
	PathDirs []string
}

type Provider struct {
	home     string
	agents   string
	sockets  string
	daemon   string
	pathDirs []string
	grace    time.Duration
}

var _ sandbox.Provider = (*Provider)(nil)

func New(cfg Config) (*Provider, error) {
	daemon, err := filepath.Abs(cfg.Daemon)
	if err != nil {
		return nil, fmt.Errorf("local sandbox provider: %w", err)
	}
	sockets := SocketDir(os.Getenv)
	if err := EnsureSocketDir(sockets); err != nil {
		return nil, fmt.Errorf("local sandbox provider: %w", err)
	}
	return &Provider{home: cfg.Home, agents: AgentsDir(cfg.Home), sockets: sockets, daemon: daemon, pathDirs: cfg.PathDirs, grace: 5 * time.Second}, nil
}

func AgentsDir(home string) string { return filepath.Join(home, "agents") }

type record struct {
	ID        string            `json:"id"`
	Image     string            `json:"image"`
	Metadata  map[string]string `json:"metadata"`
	CreatedAt time.Time         `json:"createdAt"`
}

func validAgent(agent string) bool {
	return agent != "" && agent != "." && agent != ".." && !strings.ContainsAny(agent, `/\`)
}

func (p *Provider) root(id string) (string, error) {
	agent, ok := strings.CutPrefix(id, IDPrefix)
	root := filepath.Join(p.agents, agent)
	_, err := os.Stat(filepath.Join(root, recordFile))
	if !ok || !validAgent(agent) || errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("local sandbox %s: %w", id, sandbox.ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("local sandbox %s: %w", id, err)
	}
	return root, nil
}

func (p *Provider) Create(ctx context.Context, req sandbox.CreateRequest) (string, error) {
	agent := req.Metadata[sandboxlayout.AgentIDMetadata]
	if !validAgent(agent) {
		return "", fmt.Errorf("local sandbox create: invalid paddock_agent_id %q", agent)
	}
	root := filepath.Join(p.agents, agent)
	for _, d := range layout {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			return "", fmt.Errorf("local sandbox create: %w", err)
		}
	}
	if err := os.Chmod(filepath.Join(root, sandboxlayout.ConfigDir), 0o700); err != nil {
		return "", fmt.Errorf("local sandbox create: %w", err)
	}
	r := record{ID: IDPrefix + agent, Image: req.Image, Metadata: maps.Clone(req.Metadata), CreatedAt: time.Now().UTC()}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", fmt.Errorf("local sandbox create: %w", err)
	}
	return r.ID, write(root, recordFile, b, 0o644)
}

// write replaces a file in a sandbox's directory, and follows no link out of it.
func write(root, name string, data []byte, mode fs.FileMode) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("local sandbox write: %w", err)
	}
	defer r.Close()
	dst := strings.TrimPrefix(path.Clean("/"+name), "/")
	tmp := path.Join(path.Dir(dst), ".paddock-write-"+ids.New("w"))
	err = r.MkdirAll(path.Dir(dst), 0o755)
	if err == nil {
		err = r.WriteFile(tmp, data, mode.Perm())
	}
	if err == nil {
		err = r.Chmod(tmp, mode.Perm())
	}
	if err == nil {
		err = r.Rename(tmp, dst)
	}
	if err != nil {
		_ = r.Remove(tmp)
		return fmt.Errorf("local sandbox write /%s: %w", dst, err)
	}
	return nil
}

func (p *Provider) List(ctx context.Context, metadata map[string]string) ([]string, error) {
	dirs, err := os.ReadDir(p.agents)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("local sandbox list: %w", err)
	}
	var ids []string
	for _, d := range dirs {
		b, err := os.ReadFile(filepath.Join(p.agents, d.Name(), recordFile))
		if !d.IsDir() || errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var r record
		if err == nil {
			err = json.Unmarshal(b, &r)
		}
		if err != nil {
			return nil, fmt.Errorf("local sandbox %s: %w", d.Name(), err)
		}
		if sandbox.Matches(r.Metadata, metadata) {
			ids = append(ids, r.ID)
		}
	}
	return ids, nil
}

func Running(home string) ([]string, error) {
	p := &Provider{agents: AgentsDir(home)}
	ids, err := p.List(context.Background(), nil)
	return slices.DeleteFunc(ids, func(id string) bool {
		sb, err := p.KeepAlive(context.Background(), id)
		return err != nil || sb.State != sandbox.StateRunning
	}), err
}

func (p *Provider) KeepAlive(ctx context.Context, id string) (sandbox.Sandbox, error) {
	root, err := p.root(id)
	if err != nil {
		return sandbox.Sandbox{}, err
	}
	state := sandbox.StatePaused
	if _, ok := supervisor(root); ok {
		state = sandbox.StateRunning
	}
	return sandbox.Sandbox{State: state, Reported: string(state)}, nil
}

func (p *Provider) Resume(ctx context.Context, id string) (sandbox.Resumed, error) {
	root, err := p.root(id)
	if err != nil {
		return sandbox.Resumed{}, err
	}
	if daemon, _ := os.Readlink(filepath.Join(root, daemonLink)); daemon == p.daemon {
		return sandbox.Resumed{}, nil
	}
	if lock, _ := held(root, locks); lock != "" {
		err = p.stop(ctx, root)
	}
	if err != nil {
		return sandbox.Resumed{}, err
	}
	link := filepath.Join(root, daemonLink)
	if err = os.MkdirAll(filepath.Dir(link), 0o755); err == nil {
		_ = os.Remove(link)
		err = os.Symlink(p.daemon, link)
	}
	if err != nil {
		return sandbox.Resumed{}, fmt.Errorf("local sandbox: link paddockd: %w", err)
	}
	return sandbox.Resumed{}, nil
}

func (p *Provider) Reboot(ctx context.Context, id string) error { return p.Pause(ctx, id) }

func (p *Provider) Pause(ctx context.Context, id string) error {
	root, err := p.root(id)
	if err != nil {
		return err
	}
	return p.stop(ctx, root)
}

func (p *Provider) Kill(ctx context.Context, id string) error {
	agent, ok := strings.CutPrefix(id, IDPrefix)
	if !ok || !validAgent(agent) {
		return nil
	}
	root := filepath.Join(p.agents, agent)
	if err := p.stop(ctx, root); err != nil {
		return err
	}
	if err := removeTree(root); err != nil {
		return fmt.Errorf("local sandbox kill %s: %w", id, err)
	}
	return nil
}

func removeTree(dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

func supervisor(root string) (int, bool) {
	return proctree.Holder(filepath.Join(root, sandboxlayout.SupervisorLock))
}

func (p *Provider) socket(root string) string {
	return SocketPath(p.sockets, p.home, filepath.Base(root), RolePlatform)
}

func (p *Provider) sandboxSocket(root string) string {
	return SocketPath(p.sockets, p.home, filepath.Base(root), RoleSandbox)
}

func (p *Provider) Connect(ctx context.Context, id string) (net.Conn, error) {
	root, err := p.root(id)
	if err != nil {
		return nil, err
	}
	c, err := new(net.Dialer).DialContext(ctx, "unix", p.sandboxSocket(root))
	if err != nil {
		return nil, fmt.Errorf("local sandbox %s: %w", id, err)
	}
	return c, nil
}

// stop is over when nobody holds one of the three locks, whoever started the holder: the source of a fork runs its
// sandbox service without a supervisor.
func (p *Provider) stop(ctx context.Context, root string) error {
	terminate := func(pid int) { _ = syscall.Kill(pid, syscall.SIGTERM) }
	_ = p.end(ctx, root, terminate, []string{sandboxlayout.SupervisorLock})
	if err := p.end(ctx, root, proctree.KillTree, locks); err != nil {
		return err
	}
	_ = os.Remove(p.socket(root))
	_ = os.Remove(p.sandboxSocket(root))
	return nil
}

func (p *Provider) end(ctx context.Context, root string, end func(pid int), locks []string) error {
	ended, deadline := 0, time.Now().Add(p.grace)
	for ; ; time.Sleep(25 * time.Millisecond) {
		lock, pid := held(root, locks)
		if lock == "" {
			return nil
		}
		if pid > 0 && pid != ended {
			end(pid)
			ended, deadline = pid, time.Now().Add(p.grace)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("local sandbox pause: %w", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("local sandbox pause: %s is still held (process %d)", path.Base(lock), pid)
		}
	}
}

func held(root string, locks []string) (lock string, pid int) {
	for _, lock := range locks {
		if pid, held := proctree.Holder(filepath.Join(root, lock)); held {
			return lock, pid
		}
	}
	return "", 0
}

func (p *Provider) RunRoot(ctx context.Context, id, script string) (sandbox.RunResult, error) {
	root, err := p.root(id)
	if err != nil {
		return sandbox.RunResult{}, err
	}
	var stdout, stderr sandbox.Output
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", script)
	cmd.Dir = filepath.Join(root, sandboxlayout.UserHome)
	cmd.Env = Environment(root, p.socket(root), p.sandboxSocket(root), p.pathDirs, os.Environ())
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = runWaitDelay
	if err = cmd.Run(); err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if _, exited := errors.AsType[*exec.ExitError](err); err != nil && !exited && !errors.Is(err, exec.ErrWaitDelay) {
		return sandbox.RunResult{}, fmt.Errorf("local sandbox %s: %w", id, err)
	}
	return sandbox.Result(cmd.ProcessState.ExitCode(), &stdout, &stderr)
}

func (p *Provider) Upload(_ context.Context, id string, data []byte) (string, error) {
	root, err := p.root(id)
	if err != nil {
		return "", err
	}
	file := sandbox.UploadPath()
	return file, write(root, file, data, 0o600)
}

func (p *Provider) Inject(_ context.Context, _ string, s sandbox.Secrets) (sandbox.Secrets, error) {
	return s, nil
}

// Check has nothing to do: the paddockd of the sandbox is the server's own.
func (p *Provider) Check(context.Context, string) error { return nil }

func (p *Provider) Close() {}

func Environment(root, socket, sandboxSocket string, pathDirs, server []string) []string {
	dirs := slices.Clone(pathDirs)
	var keep []string
	for _, kv := range server {
		switch k, v, _ := strings.Cut(kv, "="); {
		case k == "PATH" && v != "":
			dirs = append(dirs, v)
		case slices.Contains([]string{"USER", "LANG", "TZ", "TMPDIR", "SHELL"}, k), strings.HasPrefix(k, "LC_"):
			keep = append(keep, kv)
		}
	}
	return append([]string{
		"PADDOCK_ROOT=" + root,
		"HOME=" + filepath.Join(root, sandboxlayout.UserHome),
		"PATH=" + strings.Join(dirs, string(os.PathListSeparator)),
		"PADDOCK_PLATFORM_SOCKET=" + socket,
		sandboxlayout.ServiceAddrEnv + "=unix://" + sandboxSocket,
		// The tool server takes a free port at every start: one that was kept may be another program's by then.
		"PADDOCK_TOOL_ADDR=127.0.0.1:0",
	}, keep...)
}
