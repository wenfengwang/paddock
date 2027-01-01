// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	workerName   = "paddock-bundle"
	maxWorkers   = 2
	workerStack  = 64 << 20
	workerMemory = 512 << 20
)

var (
	workerTime = 10 * time.Second
	workers    = make(chan struct{}, maxWorkers)
)

type job struct {
	File  string
	Files []File
}

type content struct {
	Content []byte
	Error   string
}

type report struct {
	Read     string
	Done     bool
	Module   *Module
	Problems []string
	Error    string
}

// esbuild cannot be stopped, and deeply nested source ends the process it runs
// in. So it runs in a process of its own: this program again, under another name.
func init() {
	if len(os.Args) == 0 || os.Args[0] != workerName {
		return
	}
	debug.SetMaxStack(workerStack)
	debug.SetMemoryLimit(workerMemory * 3 / 4)
	time.AfterFunc(2*workerTime, func() { os.Exit(1) })
	if err := errors.Join(limitMemory(), work(os.Stdin, os.Stdout)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

type remote struct {
	files []File
	mu    sync.Mutex
	in    *gob.Decoder
	out   *gob.Encoder
}

func (r *remote) Files() []File { return r.files }

func (r *remote) Read(path string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var c content
	if err := r.out.Encode(report{Read: path}); err != nil {
		return nil, err
	}
	if err := r.in.Decode(&c); err != nil {
		return nil, err
	}
	if c.Error != "" {
		return nil, errors.New(c.Error)
	}
	return c.Content, nil
}

func work(in io.Reader, out io.Writer) error {
	r := &remote{in: gob.NewDecoder(in), out: gob.NewEncoder(out)}
	var j job
	if err := r.in.Decode(&j); err != nil {
		return err
	}
	r.files = j.Files
	m, problems, err := bundle(r, j.File)
	done := report{Done: true, Module: m, Problems: problems}
	if err != nil {
		done.Error = err.Error()
	}
	return r.out.Encode(done)
}

func Bundle(t Tree, file string) (*Module, []string, error) {
	workers <- struct{}{}
	defer func() { <-workers }()
	m, problems, err := inWorker(t, file)
	if err != nil {
		return nil, nil, fmt.Errorf("agentdir: bundle %s: %w", file, err)
	}
	return m, problems, nil
}

func inWorker(t Tree, file string) (*Module, []string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), workerTime)
	defer cancel()
	self := "/proc/self/exe"
	if runtime.GOOS != "linux" {
		var err error
		if self, err = os.Executable(); err != nil {
			return nil, nil, err
		}
	}
	cmd := exec.CommandContext(ctx, self)
	cmd.Args, cmd.Env, cmd.Dir = []string{workerName}, []string{"GOMAXPROCS=2", "GOTRACEBACK=none", "GORACE=atexit_sleep_ms=0"}, "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var said bytes.Buffer
	cmd.Stderr = &said
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	s := supply{t: t}
	err = s.run(job{file, t.Files()}, gob.NewEncoder(in), gob.NewDecoder(out))
	in.Close()
	if err != nil {
		cancel()
	}
	ended := cmd.Wait()
	switch {
	case s.unread != nil:
		return nil, nil, s.unread
	case err == nil && s.last.Error != "":
		return nil, nil, errors.New(s.last.Error)
	case err == nil:
		return s.last.Module, s.last.Problems, nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, []string{fmt.Sprintf("%s takes more than %v to bundle. Make it and what it imports simpler.", quote(file), workerTime)}, nil
	case s.reads > 0:
		return nil, []string{quote(file) + " cannot be bundled: it or a file it imports is nested too deeply, or needs too much memory. Make it simpler."}, nil
	}
	first, _, _ := strings.Cut(said.String(), "\n")
	return nil, nil, fmt.Errorf("the process that bundles ended: %w: %s", errors.Join(err, ended), first)
}

type supply struct {
	t      Tree
	reads  int
	unread error
	last   report
}

func (s *supply) run(j job, to *gob.Encoder, from *gob.Decoder) error {
	if err := to.Encode(j); err != nil {
		return err
	}
	for {
		s.last = report{}
		if err := from.Decode(&s.last); err != nil || s.last.Done {
			return err
		}
		s.reads++
		b, err := s.t.Read(s.last.Read)
		c := content{Content: b}
		if err != nil {
			s.unread, c.Error = err, err.Error()
		}
		if err := to.Encode(c); err != nil {
			return err
		}
	}
}
