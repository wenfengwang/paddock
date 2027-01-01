// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wenfengwang/paddock/internal/program"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const (
	scrollback = 1 << 20
	lastOutput = 100 * time.Millisecond
	running    = "running"
	exited     = "exited"
)

var ptyID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// terminal is one that was opened, until it is closed. The service's mu holds info and printed.
type terminal struct {
	req    *svcv1.OpenPtyRequest
	cmd    *exec.Cmd
	kill   context.CancelFunc
	master *os.File
	output program.Tail
	done   chan struct{}

	info    *svcv1.Pty
	printed chan struct{} // closed when there is more output, and when the terminal is over
}

// start runs the command in a terminal of its own.
func (t *terminal) start() error {
	if runtime.GOOS != "linux" {
		return status.Error(codes.Unimplemented, "pty: terminals need Linux")
	}
	master, slave, err := pty.Open()
	if err != nil {
		return status.Errorf(codes.Unimplemented, "pty: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	// A read of the library's file cannot be ended while a program holds the terminal.
	fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err := errors.Join(err, unix.SetNonblock(fd, true)); err != nil {
		return status.Errorf(codes.Internal, "pty: %v", err)
	}
	t.master = os.NewFile(uintptr(fd), master.Name())
	t.resize()
	t.cmd.Stdin, t.cmd.Stdout, t.cmd.Stderr = slave, slave, slave
	t.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := t.cmd.Start(); err != nil {
		t.master.Close()
		return notStarted("pty", err)
	}
	return nil
}

func (t *terminal) resize() {
	pty.Setsize(t.master, &pty.Winsize{Cols: uint16(t.info.Cols), Rows: uint16(t.info.Rows)})
}

func (t *terminal) look() *svcv1.Pty {
	info := proto.Clone(t.info).(*svcv1.Pty)
	if info.State == running {
		if group, err := unix.IoctlGetInt(int(t.master.Fd()), unix.TIOCGPGRP); err == nil && group > 0 && group != t.cmd.Process.Pid {
			name, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", group))
			info.Foreground = &svcv1.PtyProcess{Pid: int32(group), Name: strings.TrimSuffix(string(name), "\n")}
		}
	}
	return info
}

// run hears the terminal until its program has ended. What that one left in the background goes on without the terminal.
func (s *Service) run(t *terminal) {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		t.cmd.Wait()
		t.master.SetReadDeadline(time.Now().Add(lastOutput))
	}()
	news := func(change func()) {
		s.mu.Lock()
		defer s.mu.Unlock()
		change()
		close(t.printed)
		t.printed = make(chan struct{})
	}
	for b := make([]byte, 32<<10); ; {
		n, err := t.master.Read(b)
		if err != nil {
			break
		}
		s.touchSoon()
		news(func() { t.output.Write(b[:n]) })
	}
	<-ended
	news(func() {
		t.info.State = exited
		if code, signal := program.Ended(t.cmd.ProcessState); signal == 0 {
			t.info.ExitCode = proto.Int32(int32(code))
		}
	})
	t.master.Close()
	close(t.done)
}

func (t *terminal) close() {
	t.kill()
	<-t.done
}

func (s *Service) OpenPty(_ context.Context, r *svcv1.OpenPtyRequest) (*svcv1.Pty, error) {
	if !ptyID.MatchString(r.GetId()) {
		return nil, status.Error(codes.InvalidArgument, "pty: the id is 1 to 64 of [A-Za-z0-9_-]")
	}
	if r.GetCols() < 0 || r.GetRows() < 0 {
		return nil, status.Error(codes.InvalidArgument, "pty: cols and rows are not negative")
	}
	r = proto.Clone(r).(*svcv1.OpenPtyRequest)
	r.AgentId, r.Cols, r.Rows = "", cmp.Or(r.Cols, 80), cmp.Or(r.Rows, 24)
	command := r.GetCommand()
	if len(command) == 0 {
		command = defaultShell()
	}
	secrets := s.report(nil, true)
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.terminals[r.GetId()]; t != nil {
		if !proto.Equal(t.req, r) {
			return nil, status.Errorf(codes.AlreadyExists, "pty: %s exists with another request", r.GetId())
		}
		return t.look(), nil
	}
	if len(s.terminals) >= maxPtys {
		return nil, status.Errorf(codes.ResourceExhausted, "pty: %d terminals are open already", maxPtys)
	}
	t := &terminal{req: r, output: program.Tail{Limit: scrollback}, done: make(chan struct{}), printed: make(chan struct{})}
	var life context.Context
	life, t.kill = context.WithCancel(context.Background())
	cmd, err := s.command(life, "pty", command, r.Cwd, secrets, r.GetEnv())
	if err != nil {
		return nil, err
	}
	cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	t.cmd, t.info = cmd, &svcv1.Pty{Id: r.GetId(), Command: command, Cwd: s.inside(cmd.Dir), Cols: r.Cols, Rows: r.Rows, State: running,
		CreatedAt: timestamppb.New(s.clk.Now())}
	if err := t.start(); err != nil {
		return nil, err
	}
	if secrets.Env == nil {
		t.output.Write([]byte(s.noSecrets() + "\r\n"))
	}
	go s.run(t)
	s.terminals[r.GetId()] = t
	return t.look(), nil
}

func (s *Service) terminal(id string) (*terminal, error) {
	if t := s.terminals[id]; t != nil {
		return t, nil
	}
	return nil, status.Errorf(codes.NotFound, "pty: no terminal %s", id)
}

func (s *Service) ListPtys(context.Context, *svcv1.ListPtysRequest) (*svcv1.ListPtysResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &svcv1.ListPtysResponse{}
	for _, id := range slices.Sorted(maps.Keys(s.terminals)) {
		out.Ptys = append(out.Ptys, s.terminals[id].look())
	}
	return out, nil
}

func (s *Service) GetPty(_ context.Context, r *svcv1.GetPtyRequest) (*svcv1.Pty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.terminal(r.GetId())
	if err != nil {
		return nil, err
	}
	return t.look(), nil
}

func (s *Service) ClosePty(ctx context.Context, r *svcv1.ClosePtyRequest) (*svcv1.ClosePtyResponse, error) {
	s.hold(ctx, true)
	s.mu.Lock()
	t, err := s.terminal(r.GetId())
	delete(s.terminals, r.GetId())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	t.close()
	return &svcv1.ClosePtyResponse{}, nil
}

func (s *Service) AttachPty(stream grpc.BidiStreamingServer[svcv1.PtyInput, svcv1.PtyOutput]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if first.GetAttach() == nil {
		return status.Error(codes.InvalidArgument, "pty: the first input is the attach")
	}
	s.mu.Lock()
	t, err := s.terminal(first.GetAttach().GetId())
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := s.show(t, stream); errors.Is(err, io.EOF) {
		return nil
	} else if err != nil {
		return err
	}
	return stream.Send(&svcv1.PtyOutput{Output: &svcv1.PtyOutput_Exit{Exit: &svcv1.PtyExit{ExitCode: t.info.ExitCode}}})
}

// show sends a client what the terminal prints, until that is over. It answers io.EOF when the client leaves before.
func (s *Service) show(t *terminal, stream grpc.BidiStreamingServer[svcv1.PtyInput, svcv1.PtyOutput]) error {
	ctx := stream.Context()
	s.mu.Lock()
	open := t.info.State == running
	full := open && t.info.Attached >= maxAttached
	if open && !full {
		t.info.Attached++
		defer s.report(func() { t.info.Attached-- }, false)
	}
	s.mu.Unlock()
	if full {
		return status.Errorf(codes.ResourceExhausted, "pty: %d clients are attached already", maxAttached)
	}
	s.hold(ctx, open)
	left := make(chan error, 1)
	go func() { left <- s.listen(t, stream) }()
	for at := 0; ; {
		s.mu.Lock()
		over, more := t.info.State == exited, t.printed
		data, printed := t.output.Since(at)
		s.mu.Unlock()
		if at > 0 && printed-len(data) > at {
			return status.Error(codes.ResourceExhausted, "pty: the client fell behind the terminal's output")
		}
		if at = printed; len(data) > 0 {
			if err := stream.Send(&svcv1.PtyOutput{Output: &svcv1.PtyOutput_Data{Data: data}}); err != nil {
				return err
			}
			continue
		}
		if over {
			return nil
		}
		select {
		case <-more:
		case err := <-left:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// listen passes on what a client types, until it leaves.
func (s *Service) listen(t *terminal, stream grpc.BidiStreamingServer[svcv1.PtyInput, svcv1.PtyOutput]) error {
	for {
		in, err := stream.Recv()
		if err != nil {
			return err
		}
		switch x := in.GetInput().(type) {
		case *svcv1.PtyInput_Data:
			s.touchSoon()
			t.master.Write(x.Data)
		case *svcv1.PtyInput_Resize:
			if x.Resize.GetCols() > 0 && x.Resize.GetRows() > 0 {
				s.mu.Lock()
				t.info.Cols, t.info.Rows = x.Resize.GetCols(), x.Resize.GetRows()
				t.resize()
				s.mu.Unlock()
			}
		}
	}
}

var defaultShell = sync.OnceValue(func() []string {
	entry, _ := exec.Command("getent", "passwd", strconv.Itoa(os.Getuid())).Output()
	fields := strings.Split(strings.TrimSpace(string(entry)), ":")
	return loginShell(fields[len(fields)-1])
})

func loginShell(shell string) []string {
	fi, err := os.Stat(shell)
	if err != nil || !filepath.IsAbs(shell) || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 ||
		slices.Contains([]string{"nologin", "false"}, filepath.Base(shell)) {
		shell = "/bin/sh"
	}
	return []string{shell, "-l"}
}
