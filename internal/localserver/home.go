// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/wenfengwang/paddock/internal/atomicfile"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/proctree"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/local"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

type Home struct{ Dir string }

func ResolveHome(dir string) (Home, error) {
	if dir == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return Home{}, fmt.Errorf("find the home directory: %w", err)
		}
		dir = filepath.Join(h, ".paddock")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Home{}, fmt.Errorf("--home: %w", err)
	}
	real, err := sandboxlayout.RealPath(abs)
	if err != nil {
		return Home{}, fmt.Errorf("--home: %w", err)
	}
	return Home{Dir: real}, nil
}

func (h Home) ConfigFile() string       { return filepath.Join(h.Dir, config.FileName) }
func (h Home) Agents() string           { return filepath.Join(h.Dir, "agents") }
func (h Home) Harnesses() string        { return filepath.Join(h.Dir, "harnesses") }
func (h Home) Postgres() string         { return filepath.Join(h.Dir, "postgres") }
func (h Home) Repositories() string     { return filepath.Join(h.Dir, "repositories") }
func (h Home) Logs() string             { return filepath.Join(h.Dir, "logs") }
func (h Home) ServerLog() string        { return filepath.Join(h.Logs(), "server.log") }
func (h Home) PostgresLog() string      { return filepath.Join(h.Logs(), "postgres.log") }
func (h Home) Run() string              { return filepath.Join(h.Dir, "run") }
func (h Home) LockFile() string         { return filepath.Join(h.Run(), "server.lock") }
func (h Home) StateFile() string        { return filepath.Join(h.Run(), "server.json") }
func (h Home) ErrorFile() string        { return filepath.Join(h.Run(), "server.error") }
func (h Home) LocalProjectFile() string { return filepath.Join(h.Run(), "local-project") }

var ErrRunning = errors.New("a paddock server already runs on this home")

// A homeLock lets go when it is closed. To close the file is not enough: a
// child that is being started has it open too, until its exec.
type homeLock struct{ *os.File }

func (l homeLock) Close() error {
	return errors.Join(syscall.Flock(int(l.Fd()), syscall.LOCK_UN), l.File.Close())
}

// lock takes the home for this process, which the lock file then names.
func (h Home) lock() (l homeLock, err error) {
	if err := os.MkdirAll(h.Run(), 0o700); err != nil {
		return l, fmt.Errorf("create %s: %w", h.Run(), err)
	}
	f, err := os.OpenFile(h.LockFile(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return l, fmt.Errorf("open the home's lock: %w", err)
	}
	take := func() error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }
	for err = take(); errors.Is(err, syscall.EWOULDBLOCK); err = take() {
		if _, held := proctree.Holder(h.LockFile()); held { // else somebody has only looked at it
			f.Close()
			return l, ErrRunning
		}
	}
	if err == nil {
		err = errors.Join(os.RemoveAll(h.StateFile()), f.Truncate(0))
	}
	if err == nil {
		_, err = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	}
	if err != nil {
		f.Close()
		return l, fmt.Errorf("take the home's lock: %w", err)
	}
	return homeLock{f}, nil
}

// state is what the server that holds the lock says of itself.
type state struct {
	BaseURL      string `json:"baseUrl"`
	Nonce        string `json:"nonce"`
	Config       string `json:"config"`
	ConfigSHA256 string `json:"configSha256"`
}

func (h Home) running() (pid int, st state, ok bool) {
	pid, _ = proctree.Holder(h.LockFile())
	b, err := os.ReadFile(h.StateFile())
	ok = pid != 0 && err == nil && json.Unmarshal(b, &st) == nil
	return pid, st, ok
}

func (h Home) write(st state) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return atomicfile.Write(h.StateFile(), bytes.NewReader(b), 0o600)
}

func (st state) configChanged() bool { return st.ConfigSHA256 != fileHash(st.Config) }

func (h Home) installer(path string) *local.Installer {
	return &local.Installer{Home: h.Dir, Path: path}
}

func pinned() []local.Harness {
	hs, _ := local.Pinned()
	return hs
}

func (h Home) InstalledHarnesses() []local.Harness {
	return h.installer("").InstalledOf(context.Background(), pinned())
}

func (h Home) InstallHarnesses(ctx context.Context, path string) (installed []local.Harness, warnings []string) {
	inst := h.installer(path)
	all := pinned()
	if err := inst.CheckNode(ctx); err != nil {
		installed = inst.InstalledOf(ctx, all)
		if len(installed) < len(all) {
			warnings = append(warnings, err.Error())
		}
		return installed, warnings
	}
	for _, c := range all {
		if err := inst.Install(ctx, c); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s %s is not installed: %v; agents on %s will be unavailable",
				c.CLI, c.Version, err, c.Name))
			continue
		}
		installed = append(installed, c)
	}
	return installed, warnings
}
