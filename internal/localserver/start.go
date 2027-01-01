// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/pgembed"
	"github.com/wenfengwang/paddock/internal/proctree"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/local"
)

const (
	healthTimeout    = 120 * time.Second
	localShutdown    = 25 * time.Second
	localSweep       = 15 * time.Second
	stopWait         = localShutdown + localSweep + pgembed.StopTimeout + 15*time.Second
	LocalProjectName = "local"
)

type StartOptions struct {
	Home            string
	Config          string
	Getenv          func(string) string
	Executable      string
	Postgres        *pgembed.Release
	CredentialsFile string
	SaveCredentials func(credential, project, baseURL string) error
}

type StartResult struct {
	BaseURL         string          `json:"baseUrl"`
	CredentialsFile string          `json:"credentialsFile"`
	Home            string          `json:"home"`
	ConfigFile      string          `json:"configFile"`
	LogFile         string          `json:"logFile"`
	Warnings        []string        `json:"warnings"`
	ConfigChanged   bool            `json:"configChanged"`
	NewSecret       string          `json:"deploymentSecret,omitempty"`
	AlreadyRunning  bool            `json:"-"`
	Postgres        string          `json:"-"`
	Sandbox         string          `json:"-"`
	Harnesses       []local.Harness `json:"-"`
	Agents          string          `json:"-"`
}

func Start(ctx context.Context, o StartOptions) (StartResult, error) {
	home, err := ResolveHome(o.Home)
	if err != nil {
		return StartResult{}, err
	}
	o.Config = cmp.Or(o.Config, home.ConfigFile())
	res := StartResult{Home: home.Dir, ConfigFile: o.Config, LogFile: home.ServerLog(), Agents: home.Agents(), Warnings: []string{},
		CredentialsFile: o.CredentialsFile, Postgres: "external database from database.url"}
	created, err := EnsureConfig(o.Config)
	if err != nil {
		return res, err
	}
	f, err := config.Load(o.Config, config.RoleServer)
	if err != nil {
		return res, err
	}
	if created {
		res.NewSecret = f.Keys.DeploymentSecret.Value()
	}
	if inst, ok := f.Sandbox.Default(); ok {
		res.Sandbox = string(inst.Kind)
	}
	pg := home.postgres(f, o.Postgres)
	if pg != nil {
		res.Postgres = fmt.Sprintf("%s on %s, data in %s", pg.Release.Version, pg.Addr(), pg.DataDir())
	}
	res.BaseURL = BaseURL(f.Server.Listen.HTTP)
	res.Warnings = append(res.Warnings, warnings(f, o.Config)...)

	lock, err := home.lock()
	switch {
	case errors.Is(err, ErrRunning):
		_, st, ok := home.running()
		if !ok {
			return res, errors.New("another paddock server start is at work on this home")
		}
		res.AlreadyRunning, res.BaseURL, res.ConfigChanged = true, st.BaseURL, st.configChanged()
		res.Harnesses = home.InstalledHarnesses()
	case err != nil:
		return res, err
	default:
		if pg != nil {
			err = pg.Install(ctx)
		}
		if err == nil {
			installed, warnings := home.InstallHarnesses(ctx, o.Getenv("PATH"))
			res.Harnesses, res.Warnings = installed, append(res.Warnings, warnings...)
		}
		lock.Close()
		if err != nil {
			return res, err
		}
		if _, err := local.FindDaemon(o.Getenv, o.Getenv("PATH")); err != nil {
			res.Warnings = append(res.Warnings, err.Error()+"; agents cannot wake")
		}
		if err := spawn(ctx, home, o, res.BaseURL); err != nil {
			return res, err
		}
	}
	project, err := os.ReadFile(home.LocalProjectFile())
	if err != nil {
		return res, err
	}
	return res, o.SaveCredentials(f.Keys.DeploymentSecret.Value(), strings.TrimSpace(string(project)), res.BaseURL)
}

func spawn(ctx context.Context, home Home, o StartOptions, base string) error {
	exe := o.Executable
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return fmt.Errorf("find the paddock executable: %w", err)
		}
	}
	if err := os.MkdirAll(home.Logs(), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", home.Logs(), err)
	}
	errLog, err := os.OpenFile(home.ServerLog(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open the server log: %w", err)
	}
	defer errLog.Close()
	cmd := exec.Command(exe, "server", "run", "--home", home.Dir, "--config", o.Config)
	cmd.Stderr = errLog
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start paddock server run: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	url := base + "/healthz"
	deadline := time.After(healthTimeout)
	for {
		if ok, err := home.healthy(ctx, url); ok || err != nil {
			return err
		}
		select {
		case err := <-exited:
			if reason, _ := os.ReadFile(home.ErrorFile()); len(reason) > 0 {
				return fmt.Errorf("paddock server run failed: %s\nsee %s", strings.TrimSpace(string(reason)), home.ServerLog())
			}
			return fmt.Errorf("paddock server run exited before it was healthy (%v); see %s", err, home.ServerLog())
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("the server did not answer %s within %s; see %s", url, healthTimeout, home.ServerLog())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// healthy says whether the server that runs on the home answers at url. Another process that answers there is an error.
func (h Home) healthy(ctx context.Context, url string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, nil
	}
	defer resp.Body.Close()
	var body struct{ Status, Nonce string }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil || body.Status != "ok" {
		return false, nil
	}
	_, st, ok := h.running()
	if ok && body.Nonce != st.Nonce {
		return false, fmt.Errorf("another process answers on %s: its /healthz does not answer the nonce this server wrote into run/server.json", url)
	}
	return ok, nil
}

type Status struct {
	Running       bool              `json:"running"`
	PID           int               `json:"pid,omitempty"`
	BaseURL       string            `json:"baseUrl,omitempty"`
	Postgres      bool              `json:"postgres"`
	Home          string            `json:"home"`
	ConfigFile    string            `json:"configFile"`
	ConfigChanged bool              `json:"configChanged"`
	Warnings      []string          `json:"warnings"`
	Harnesses     map[string]string `json:"harnesses"`
}

func GetStatus(homeDir, configFile string) (Status, error) {
	home, err := ResolveHome(homeDir)
	if err != nil {
		return Status{}, err
	}
	configFile = cmp.Or(configFile, home.ConfigFile())
	pid, server, running := home.running()
	st := Status{Home: home.Dir, ConfigFile: configFile, Warnings: []string{}, Harnesses: map[string]string{},
		Postgres: (&pgembed.Server{Dir: home.Postgres()}).Running(), Running: running}
	if running {
		st.PID, st.BaseURL, st.ConfigChanged = pid, server.BaseURL, server.configChanged()
	}
	for _, c := range home.InstalledHarnesses() {
		st.Harnesses[c.CLI] = c.Version
	}
	if _, err := os.Stat(configFile); err == nil {
		if f, err := config.Load(configFile, config.RoleServer); err != nil {
			st.Warnings = append(st.Warnings, err.Error())
		} else {
			st.Warnings = append(st.Warnings, warnings(f, configFile)...)
		}
	}
	return st, nil
}

func RunningAgents(homeDir string) (int, error) {
	home, err := ResolveHome(homeDir)
	if err != nil {
		return 0, err
	}
	ids, err := local.Running(home.Dir)
	return len(ids), err
}

var ErrNotRunning = errors.New("no paddock server runs on this home")

func Stop(ctx context.Context, homeDir string, getenv func(string) string) error {
	home, err := ResolveHome(homeDir)
	if err != nil {
		return err
	}
	pid, _, ok := home.running()
	if !ok {
		return ErrNotRunning
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("signal the server (pid %d): %w", pid, err)
	}
	deadline := time.After(stopWait)
	for holder := pid; holder == pid; holder, _ = proctree.Holder(home.LockFile()) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("the server (pid %d) did not stop within %s", pid, stopWait)
		case <-time.After(100 * time.Millisecond):
		}
	}
	local.RemoveSockets(home.Dir, getenv)
	return nil
}
