// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/types"
)

type Command struct {
	Name, Path, Dir string
	Args, Env       []string
	User            *adapter.User
	Grace           time.Duration
	OnLine          func(line []byte)
	Redact          func(text string) string
}

type Process struct {
	command Command
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stderr  errorOutput
	last    string
	killed  atomic.Bool
	done    chan struct{}

	mu    sync.Mutex
	queue [][]byte
}

const (
	keptErrorOutput = 16 << 10
	lastErrorOutput = 2 << 10
)

type errorOutput []byte

func (o *errorOutput) Write(p []byte) (int, error) {
	*o = append(*o, p...)
	*o = (*o)[max(len(*o)-keptErrorOutput, 0):]
	return len(p), nil
}

func (o errorOutput) last(redact func(string) string) string {
	text := strings.ToValidUTF8(string(o), "\uFFFD")
	if redact != nil {
		text = redact(text)
	}
	text = strings.Trim(text, "\r\n")
	return strings.ToValidUTF8(text[max(len(text)-lastErrorOutput, 0):], "")
}

func (c Command) cmd(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = c.Dir, c.Env, time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if u := c.User; u != nil {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: u.UID, Gid: u.GID, Groups: u.Groups}
	}
	return cmd
}

// Output runs the command to its end and returns what it wrote to its standard output.
func (c Command) Output(ctx context.Context) ([]byte, error) { return c.cmd(ctx).Output() }

func Start(c Command) (*Process, error) {
	c.Name, c.Grace = cmp.Or(c.Name, c.Path), cmp.Or(c.Grace, 5*time.Second)
	p := &Process{command: c, cmd: c.cmd(context.Background()), done: make(chan struct{})}
	p.cmd.Stderr = &p.stderr
	stdout, err := p.cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("%s: stdout: %w", c.Name, err)
	}
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		return nil, fmt.Errorf("%s: stdin: %w", c.Name, err)
	}
	if err := p.cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: start: %w", c.Name, err)
	}
	go p.read(stdout)
	return p, nil
}

func (p *Process) Pid() int { return p.cmd.Process.Pid }

func (p *Process) read(stdout io.Reader) {
	r := bufio.NewReaderSize(stdout, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if line = bytes.TrimRight(line, "\r\n"); len(line) > 0 && p.command.OnLine != nil {
			p.command.OnLine(line)
		}
		if err != nil {
			break
		}
	}
	_ = p.cmd.Wait()
	killGroups(groupsUnder(p.Pid()))
	p.last = p.stderr.last(p.command.Redact)
	close(p.done)
}

// Send writes v as a line, after those before it. What a process that has ended was sent is lost.
func (p *Process) Send(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("%s: encode: %v", p.command.Name, err))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queue = append(p.queue, append(data, '\n'))
	if len(p.queue) == 1 {
		go p.flush()
	}
}

func (p *Process) flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.queue) > 0 {
		next := p.queue[0]
		p.mu.Unlock()
		_, _ = p.stdin.Write(next)
		p.mu.Lock()
		p.queue = p.queue[1:]
	}
}

func (p *Process) Done() <-chan struct{} { return p.done }

// Err says how the process has ended, and nothing while it runs.
func (p *Process) Err() error {
	select {
	case <-p.done:
		return p.ExitError()
	default:
		return nil
	}
}

func (p *Process) Killed() bool { return p.killed.Load() }

func (p *Process) Kill() {
	p.killed.Store(true)
	if p.Err() == nil {
		killGroups(groupsUnder(p.Pid()))
	}
}

func (p *Process) Close() {
	var groups []int
	if p.Err() == nil {
		groups = groupsUnder(p.Pid())
	}
	_ = p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(p.command.Grace):
		p.Kill()
	}
	killGroups(groups)
	<-p.done
}

// ExitError is for a process that is done.
func (p *Process) ExitError() *types.TurnError {
	msg := p.command.Name + " ended: " + p.cmd.ProcessState.String()
	if p.last != "" {
		msg += "\n" + p.last
	}
	return &types.TurnError{Type: types.ErrorHarnessFailed, Message: msg}
}
