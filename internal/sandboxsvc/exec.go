// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	"github.com/wenfengwang/paddock/internal/program"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

const (
	defaultExecTimeout = 60
	maxExecTimeout     = 3600

	daemonWait = 10 * time.Second
)

func (s *Service) dir(cwd *string) string {
	switch {
	case cwd == nil || *cwd == "":
		return s.cfg.Workspace
	case filepath.IsAbs(*cwd):
		return sandboxlayout.HostPath(s.cfg.Root, *cwd)
	}
	return filepath.Join(s.cfg.Workspace, filepath.Clean("/"+*cwd))
}

// command is a program that a client starts, with the directories of the sandbox and the secrets that the daemon said.
func (s *Service) command(ctx context.Context, what string, command []string, cwd *string, secrets holdreport.Answer,
	env map[string]string) (*exec.Cmd, error) {
	dir := s.dir(cwd)
	fi, err := os.Stat(dir)
	switch {
	case err != nil || !fi.IsDir():
		return nil, status.Errorf(codes.FailedPrecondition, "%s: the working directory %s does not exist", what, s.inside(dir))
	case secrets.Error != "":
		return nil, status.Errorf(codes.Internal, "%s: the agent's secrets: %s", what, secrets.Error)
	case secrets.Env == nil && s.clk.Now().Sub(s.waitingSince()) < daemonWait:
		return nil, status.Errorf(codes.Unavailable, "%s: the daemon, which has the agent's secrets, does not answer", what)
	}
	cmd := program.Command(ctx, command[0], command[1:]...)
	cmd.Dir, cmd.Env = dir, secretenv.Environ(os.Environ(), secrets.Env, env)
	return cmd, nil
}

func (s *Service) noSecrets() string {
	return "paddock: the agent's daemon does not run, so this program has none of the agent's secrets. The files in " +
		filepath.Join(s.cfg.Root, sandboxlayout.LogDir) + " say why."
}

func notStarted(what string, err error) error {
	code := codes.FailedPrecondition
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		code = codes.NotFound
	}
	return status.Errorf(code, "%s: %v", what, err)
}

func (s *Service) Exec(r *svcv1.ExecRequest, stream grpc.ServerStreamingServer[svcv1.ExecFrame]) error {
	if len(r.GetCommand()) == 0 || r.GetCommand()[0] == "" {
		return status.Error(codes.InvalidArgument, "exec: a command is required")
	}
	timeout := int32(defaultExecTimeout)
	if r.TimeoutSeconds != nil {
		timeout = r.GetTimeoutSeconds()
	}
	if timeout <= 0 || timeout > maxExecTimeout {
		return status.Errorf(codes.InvalidArgument, "exec: timeout_seconds must be 1 to %d", maxExecTimeout)
	}
	select {
	case s.execs <- struct{}{}:
		defer s.report(func() { <-s.execs }, false)
	default:
		return status.Errorf(codes.ResourceExhausted, "exec: %d execs run already", maxExecs)
	}
	ctx, kill := context.WithCancel(stream.Context())
	defer kill()
	secrets := s.report(nil, false)
	cmd, err := s.command(ctx, "exec", r.GetCommand(), r.Cwd, secrets, r.GetEnv())
	if err != nil {
		return err
	}
	var sending sync.Mutex
	send := func(f *svcv1.ExecFrame) error {
		sending.Lock()
		defer sending.Unlock()
		return stream.Send(f)
	}
	stdout := &text{send: func(t string) error { return send(&svcv1.ExecFrame{Frame: &svcv1.ExecFrame_Stdout{Stdout: t}}) }}
	stderr := &text{send: func(t string) error { return send(&svcv1.ExecFrame{Frame: &svcv1.ExecFrame_Stderr{Stderr: t}}) }}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(r.GetStdin()), stdout, stderr
	started := s.clk.Now()
	sending.Lock()
	if err := cmd.Start(); err != nil {
		return notStarted("exec", err)
	}
	stream.SendHeader(nil)
	if secrets.Env == nil {
		stream.Send(&svcv1.ExecFrame{Frame: &svcv1.ExecFrame_Stderr{Stderr: s.noSecrets() + "\n"}})
	}
	sending.Unlock()
	timer := s.clk.AfterFunc(time.Duration(timeout)*time.Second, kill)
	defer timer.Stop()
	cmd.Wait()
	stdout.end()
	stderr.end()
	exit := &svcv1.ExecExit{DurationMs: s.clk.Now().Sub(started).Milliseconds()}
	if code, signal := program.Ended(cmd.ProcessState); signal != 0 {
		exit.Signal = proto.String(unix.SignalName(signal))
	} else {
		exit.ExitCode = proto.Int32(int32(code))
	}
	return stream.Send(&svcv1.ExecFrame{Frame: &svcv1.ExecFrame_Exit{Exit: exit}})
}

// text sends what a program prints in whole characters.
type text struct {
	send func(string) error
	rest []byte
}

func (t *text) Write(b []byte) (int, error) {
	data := append(t.rest, b...)
	n := validPrefix(data)
	t.rest = data[n:]
	if n == 0 {
		return len(b), nil
	}
	return len(b), t.send(strings.ToValidUTF8(string(data[:n]), "\uFFFD"))
}

func (t *text) end() {
	if len(t.rest) > 0 {
		t.send("\uFFFD")
	}
}

func validPrefix(b []byte) int {
	for i := max(0, len(b)-utf8.UTFMax+1); i < len(b); i++ {
		if utf8.RuneStart(b[i]) && !utf8.FullRune(b[i:]) {
			return i
		}
	}
	return len(b)
}
