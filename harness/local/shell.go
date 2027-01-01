// SPDX-License-Identifier: Apache-2.0

package local

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"go.paddockai.dev/harness/core"
)

type shell struct {
	command    string
	background bool
	cancel     context.CancelFunc
	done       chan struct{}
	prefix     output
	tail       shellTail
	code       int
	err        error
}

// StartShell starts one command. A caller can keep following the same shell
// in the background without restarting it. Its lifetime is bounded by ctx and its timeout.
func (tools *Tools) StartShell(ctx context.Context, args json.RawMessage, allowBackground bool) (core.Shell, error) {
	if err := tools.check(); err != nil {
		return nil, err
	}
	in := struct {
		Command    string
		Timeout    int
		Background *bool `json:"run_in_background"`
	}{Timeout: 120000, Background: new(bool)}
	if err := decode(args, &in); err != nil {
		return nil, err
	}
	if in.Background == nil {
		return nil, fmt.Errorf("run_in_background must be a boolean")
	}
	limit := 600000
	if *in.Background {
		if !allowBackground {
			return nil, fmt.Errorf("background Bash is not available here")
		}
		limit = 86400000
	}
	if strings.TrimSpace(in.Command) == "" || in.Timeout < 1 || in.Timeout > limit {
		return nil, fmt.Errorf("expected a command and timeout between 1 and %d ms", limit)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(in.Timeout)*time.Millisecond)
	s := &shell{command: in.Command, background: *in.Background, cancel: cancel, done: make(chan struct{}), code: -1}
	cmd := exec.CommandContext(ctx, "/bin/bash", "--noprofile", "--norc", "-c", "--", in.Command)
	cmd.Dir, cmd.Env = tools.dir, tools.env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = nil
	cmd.WaitDelay = time.Second
	out := io.MultiWriter(&s.prefix, &s.tail)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("bash: %w", err)
	}
	killGroup := sync.OnceFunc(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	stop := context.AfterFunc(ctx, killGroup)
	go func() {
		err := cmd.Wait()
		stop()
		killGroup()
		if ctx.Err() != nil {
			s.err = ctx.Err()
		} else {
			if cmd.ProcessState != nil {
				s.code = cmd.ProcessState.ExitCode()
			}
			if err != nil {
				s.err = fmt.Errorf("bash: %w", err)
			}
		}
		cancel()
		close(s.done)
	}()
	return s, nil
}

func (s *shell) Done() <-chan struct{} { return s.done }
func (s *shell) Cancel()               { s.cancel() }
func (s *shell) Command() string       { return s.command }
func (s *shell) Background() bool      { return s.background }

func (s *shell) Result() (string, *int, error) {
	<-s.done
	var code *int
	if n := s.code; n >= 0 {
		code = &n
	}
	return s.prefix.String(), code, s.err
}

type shellTail struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	total int64
}

func (t *shellTail) Write(p []byte) (int, error) {
	const limit = 8 << 10
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	t.total += int64(n)
	p = p[max(0, n-limit):]
	t.buf.Next(max(0, t.buf.Len()+len(p)-limit))
	t.buf.Write(p)
	return n, nil
}

func (s *shell) Output() core.TaskOutput {
	t := &s.tail
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.buf.Bytes()
	truncated := t.total > int64(len(b))
	for truncated && len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return core.TaskOutput{Text: strings.ToValidUTF8(string(b), "?"), TotalBytes: t.total, Truncated: truncated}
}
