// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/internal/program"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	minNode   = "22.14"
	maxResult = 64 << 20
)

//go:embed runner.mjs
var runner []byte

type task struct {
	Op            string               `json:"op"`
	Name          string               `json:"name"`
	Code          string               `json:"code"`
	Request       *linkv1.InboxRequest `json:"request,omitempty"`
	Tick          *tick                `json:"tick,omitempty"`
	URL           string               `json:"url,omitempty"`
	State         json.RawMessage      `json:"state,omitempty"`
	Source        string               `json:"source,omitempty"`
	Messages      int64                `json:"messages,omitempty"`
	MessageBytes  int64                `json:"messageBytes,omitempty"`
	ResponseBytes int64                `json:"responseBytes,omitempty"`
}

type tick struct {
	ScheduledAt string `json:"scheduledAt"`
	StartedAt   string `json:"startedAt"`
}

type result struct {
	Begun    bool                   `json:"begun"`
	Error    *thrown                `json:"error"`
	Problem  string                 `json:"problem"`
	Stuck    bool                   `json:"stuck"`
	Exited   *thrown                `json:"exited"`
	Old      string                 `json:"old"`
	Absent   bool                   `json:"absent"`
	Connects bool                   `json:"connects"`
	Schedule *linkv1.EntrySchedule  `json:"schedule"`
	State    json.RawMessage        `json:"state"`
	Response *linkv1.InboxResponse  `json:"response"`
	Messages []*linkv1.InboxMessage `json:"messages"`
}

type thrown struct {
	Kind   string    `json:"kind"`
	Text   string    `json:"text"`
	Head   string    `json:"head"`
	Frames string    `json:"frames"`
	Cause  *thrown   `json:"cause"`
	Errors []*thrown `json:"errors"`
}

// process is a node that does one task. It is started before there is one, because node takes a while to be ready.
type process struct {
	cmd    *exec.Cmd
	task   *os.File
	begun  atomic.Bool
	result chan *result
	output *program.Tail
	stop   context.CancelFunc
	ended  chan struct{}
}

func (h *Host) start(env []string) (*process, error) {
	node, err := lookPath("node", env)
	if err != nil {
		return nil, fmt.Errorf("inbox functions need Node %s or newer, and there is no node on the PATH of this sandbox. Install it, or put it on the PATH", minNode)
	}
	if err := h.writeRunner(); err != nil {
		return nil, err
	}
	p := &process{result: make(chan *result, 1), output: &program.Tail{Limit: int(h.limits().GetOutputBytes())}, ended: make(chan struct{})}
	taskR, taskW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("start node: %w", err)
	}
	defer taskR.Close()
	resultR, resultW, err := os.Pipe()
	if err != nil {
		taskW.Close()
		return nil, fmt.Errorf("start node: %w", err)
	}
	defer resultW.Close()
	var ctx context.Context
	ctx, p.stop = context.WithCancel(h.ctx)
	p.task, p.cmd = taskW, program.Command(ctx, node, h.runnerFile())
	p.cmd.Dir, p.cmd.Env = h.o.Home, env
	p.cmd.Stdout, p.cmd.Stderr = p.output, p.output
	p.cmd.ExtraFiles = []*os.File{taskR, resultW}
	h.o.User.Cmd(p.cmd)
	if err := p.cmd.Start(); err != nil {
		taskW.Close()
		resultR.Close()
		return nil, fmt.Errorf("start node: %w", err)
	}
	go p.listen(resultR)
	h.work.Go(func() {
		defer close(p.ended)
		p.cmd.Wait()
		syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		p.task.Close()
	})
	return p, nil
}

func (p *process) listen(r io.ReadCloser) {
	defer r.Close()
	defer close(p.result)
	for d := json.NewDecoder(io.LimitReader(r, maxResult)); ; {
		res := &result{}
		if err := d.Decode(res); err != nil {
			return
		}
		if !res.Begun {
			p.result <- res
			return
		}
		p.begun.Store(true)
	}
}

func (p *process) kill() {
	p.stop()
	<-p.ended
}

type outcome struct {
	*result
	output  string
	timeout bool
	ended   string
}

var errNotBegun = errors.New("node ended before it took the function")

// do has the process do its task. Nothing of it runs any more when do returns.
func (p *process) do(ctx context.Context, t *task, limit time.Duration) (o outcome, err error) {
	go func() {
		if b, err := json.Marshal(t); err == nil {
			p.task.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...))
		}
	}()
	select {
	case o.result = <-p.result:
	case <-time.After(limit):
		o.timeout = true
	case <-ctx.Done():
	}
	p.kill()
	if err := ctx.Err(); err != nil {
		return o, err
	}
	o.output = p.output.String()
	if o.result == nil && !o.timeout {
		code, signal := program.Ended(p.cmd.ProcessState)
		if o.ended = fmt.Sprint("exit code ", code); signal != 0 {
			o.ended = "signal " + signal.String()
		}
		if !p.begun.Load() {
			return o, fmt.Errorf("%w (%s): %s", errNotBegun, o.ended, strings.TrimSpace(o.output))
		}
	}
	return o, nil
}

func lookPath(name string, env []string) (string, error) {
	path := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		file := filepath.Join(dir, name)
		if fi, err := os.Stat(file); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return file, nil
		}
	}
	return "", exec.ErrNotFound
}
