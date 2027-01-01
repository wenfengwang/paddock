// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

var errNoCommand = errors.New("MCP server command not found")

type program struct {
	stdin  io.WriteCloser
	kill   func()
	calls  sync.Map // where each request waits for its answer, by id
	done   chan struct{}
	failed error // why no more answers come; set before done closes
}

func start(spec Server, dir string, env []string) (*program, error) {
	env = append([]string{}, env...)
	for key, value := range spec.Env {
		if key == "" || strings.Contains(key, "=") {
			return nil, errors.New("invalid MCP server environment")
		}
		env = append(env, key+"="+value)
	}
	cmd := exec.Command(spec.Command, spec.Args...)
	if !strings.Contains(spec.Command, "/") {
		cmd = exec.Command("/usr/bin/env", append([]string{"--", spec.Command}, spec.Args...)...)
	}
	cmd.Dir, cmd.Env = dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, errors.New("cannot open MCP server stdin")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, errors.New("cannot open MCP server stdout")
	}
	if err := cmd.Start(); err != nil {
		return nil, errors.New("cannot start MCP server")
	}
	p := &program{stdin: stdin, done: make(chan struct{})}
	p.kill = sync.OnceFunc(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = stdout.Close()
	})
	go func() {
		defer close(p.done)
		p.failed = p.read(stdout)
		defer time.AfterFunc(time.Second, p.kill).Stop()
		_ = cmd.Wait()
		p.kill()
		if cmd.ProcessState.ExitCode() == 127 {
			p.failed = errNoCommand
		}
	}()
	return p, nil
}

func (p *program) read(stdout io.Reader) error {
	s := bufio.NewScanner(stdout)
	s.Buffer(nil, maxResponse)
	for s.Scan() {
		if len(s.Bytes()) == 0 {
			continue
		}
		msg, err := decode(s.Bytes(), func(line []byte) { go p.write(context.Background(), line) })
		if err != nil {
			return err
		}
		if msg == nil {
			continue
		}
		if answer, ok := p.calls.LoadAndDelete(string(msg.ID)); ok {
			answer.(chan *message) <- msg
		}
	}
	if s.Err() != nil {
		return errors.New("cannot read MCP response")
	}
	return errors.New("MCP server exited")
}

func (p *program) send(ctx context.Context, req message, data []byte) (*message, error) {
	answer := make(chan *message, 1)
	if req.ID != nil {
		p.calls.Store(string(req.ID), answer)
		defer p.calls.Delete(string(req.ID))
	}
	if err := p.write(ctx, data); err != nil || req.ID == nil {
		return nil, err
	}
	select {
	case msg := <-answer:
		return msg, nil
	case <-p.done:
		select {
		case msg := <-answer:
			return msg, nil
		default:
			return nil, p.failed
		}
	case <-ctx.Done():
		if req.Method == "tools/call" {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			data, _ := json.Marshal(message{JSONRPC: "2.0", Method: "notifications/cancelled", Params: map[string]any{"requestId": req.ID}})
			_ = p.write(ctx, data)
		}
		return nil, ctx.Err()
	}
}

// write ends the program if it does not take the line before ctx is done.
func (p *program) write(ctx context.Context, line []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, p.kill)()
	if _, err := p.stdin.Write(append(line, '\n')); err != nil {
		p.kill()
		<-p.done
		return p.failed
	}
	return nil
}

func (p *program) close() {
	_ = p.stdin.Close()
	defer time.AfterFunc(time.Second, p.kill).Stop()
	<-p.done
}
