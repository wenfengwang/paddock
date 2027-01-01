// SPDX-License-Identifier: AGPL-3.0-only

package setup

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/wenfengwang/paddock/internal/atomicfile"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/program"
)

const (
	None      State = "none"
	Running   State = "running"
	Completed State = "completed"
	Failed    State = "failed"

	maxTime    = 15 * time.Minute
	maxRuns    = 3
	outputTail = 3 << 10
)

type State string

type Result struct {
	State  State  `json:"state"`
	Commit string `json:"commit"`
	Error  string `json:"error,omitempty"`
	Runs   int    `json:"runs,omitempty"`
}

type Options struct {
	Record    string
	Workspace string
	User      *account.User

	maxTime time.Duration
}

type Setup struct {
	o      Options
	result Result
}

func Open(o Options) (*Setup, error) {
	s := &Setup{o: o}
	b, err := os.ReadFile(o.Record)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("the setup script's result: %w", err)
	}
	_ = json.Unmarshal(b, &s.result)
	return s, nil
}

func (s *Setup) Result() Result { return s.result }

func (s *Setup) Due() bool { return s.result.State == "" || s.result.State == Running }

func (s *Setup) Run(ctx context.Context, v *directory.Version, env map[string]string) (bool, error) {
	if v.Setup == "" {
		return false, s.record(Result{State: None, Commit: v.Commit})
	}
	r := Result{State: Running, Commit: v.Commit, Runs: s.result.Runs + 1}
	if r.Runs > maxRuns {
		return false, s.failed(r, fmt.Errorf("%s was interrupted %d times, because the sandbox or paddockd ended while it ran", v.Setup, maxRuns))
	}
	if err := s.record(r); err != nil {
		s.result.State, s.result.Error = Failed, err.Error()
		return false, err
	}
	if err := s.script(ctx, v, env); err != nil {
		if ctx.Err() != nil {
			return true, err
		}
		return true, s.failed(r, err)
	}
	r.State = Completed
	return true, s.record(r)
}

func (s *Setup) failed(r Result, err error) error {
	r.State, r.Error = Failed, err.Error()
	return errors.Join(err, s.record(r))
}

func (s *Setup) record(r Result) error {
	s.result = r
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := atomicfile.Write(s.o.Record, bytes.NewReader(b), 0o600); err != nil {
		return fmt.Errorf("write the setup script's result: %w", err)
	}
	return nil
}

func (s *Setup) script(ctx context.Context, v *directory.Version, env map[string]string) error {
	root, err := os.OpenRoot(v.Dir)
	if err != nil {
		return err
	}
	info, err := root.Stat(filepath.FromSlash(v.Setup))
	root.Close()
	if err != nil {
		return err
	}
	args := []string{filepath.Join(v.Dir, filepath.FromSlash(v.Setup))}
	if info.Mode()&0o111 == 0 {
		args = append([]string{"/bin/sh"}, args...)
	}
	limit := cmp.Or(s.o.maxTime, maxTime)
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := program.Command(ctx, args[0], args[1:]...)
	cmd.Dir, cmd.Env = s.o.Workspace, os.Environ()
	for _, k := range slices.Sorted(maps.Keys(env)) {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	s.o.User.Cmd(cmd)
	out := &program.Tail{Limit: outputTail}
	cmd.Stdout, cmd.Stderr = out, out
	err = cmd.Run()
	switch {
	case err == nil || errors.Is(err, exec.ErrWaitDelay):
		return nil
	case ctx.Err() == context.DeadlineExceeded:
		return fmt.Errorf("%s did not end within %s\n%s", v.Setup, limit, lines(out))
	}
	return fmt.Errorf("%s failed: %w\n%s", v.Setup, err, lines(out))
}

// lines is the end of what the script printed. It begins with a whole line.
func lines(out *program.Tail) []byte {
	end, all := out.Since(0)
	if _, rest, ok := bytes.Cut(end, []byte("\n")); ok && len(end) < all && len(rest) > 0 {
		return rest
	}
	return end
}
