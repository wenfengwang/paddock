// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/internal/atomicfile"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/proctree"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const (
	ExitCrash   = 1
	ExitUpdate  = 75
	ExitRestart = 76
	ExitUnheard = 77

	StartEnv           = "PADDOCK_START"
	PreviousVersionEnv = "PADDOCK_PREVIOUS_VERSION"
)

type SupervisorConfig struct {
	Paths Paths
	User  *account.User
	Log   *slog.Logger

	pause time.Duration
}

type supervisor struct {
	SupervisorConfig
	start    linkv1.Start
	previous string

	mu   sync.Mutex
	runs map[int]*process
}

type process struct {
	name  string
	pid   int
	began time.Time
	exit  chan int
}

// Supervise keeps a daemon and a sandbox service running until ctx ends. The sandbox service lives on when a daemon ends,
// unless that is for an update, and ends last.
func Supervise(ctx context.Context, cfg SupervisorConfig, restart <-chan os.Signal) error {
	start, err := firstStart(cfg.Paths)
	if err != nil {
		return err
	}
	cfg.pause = cmp.Or(cfg.pause, time.Second)
	s := &supervisor{SupervisorConfig: cfg, start: start, runs: map[int]*process{}}
	if err := setSubreaper(); err != nil {
		s.Log.WarnContext(ctx, "supervisor: becoming the subreaper", "err", err)
	}
	defer s.reap()()
	serving, stop := context.WithCancel(context.WithoutCancel(ctx))
	var service sync.WaitGroup
	service.Go(func() {
		s.keep(serving, nil, func() bool { return s.runSandbox(serving) })
	})
	s.keep(ctx, restart, func() bool { return s.runDaemon(ctx, restart) })
	s.sweep()
	stop()
	service.Wait()
	s.Log.InfoContext(ctx, "supervisor: stopped")
	return nil
}

func firstStart(paths Paths) (linkv1.Start, error) {
	marker := paths.FirstBootMarker()
	if _, err := os.Stat(marker); err == nil {
		return linkv1.Start_START_REBOOT, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("read the first-boot marker: %w", err)
	}
	if err := atomicfile.Write(marker, strings.NewReader(""), 0o644); err != nil {
		return 0, fmt.Errorf("write the first-boot marker: %w", err)
	}
	return linkv1.Start_START_FIRST_BOOT, nil
}

// keep runs a program again each time it has ended: at once after a planned end, else after a pause. The pause doubles
// up to half a minute, and is short again after a run of more than a minute.
func (s *supervisor) keep(ctx context.Context, asked <-chan os.Signal, run func() (planned bool)) {
	pause := s.pause
	for ctx.Err() == nil {
		began := time.Now()
		planned := run()
		if planned || time.Since(began) > time.Minute {
			pause = s.pause
		}
		if planned {
			continue
		}
		select {
		case <-ctx.Done():
		case <-asked:
		case <-time.After(pause):
		}
		pause = min(2*pause, 30*s.pause)
	}
}

func (s *supervisor) runDaemon(ctx context.Context, restart <-chan os.Signal) (planned bool) {
	version, _ := os.Readlink(s.Paths.join(sandboxlayout.CurrentDir))
	cmd := s.command()
	cmd.Env = s.User.Env(append(os.Environ(), StartEnv+"="+s.start.String(), PreviousVersionEnv+"="+s.previous))
	p := s.launch(ctx, "the daemon", cmd, "start", s.start.String())
	if p == nil {
		return false
	}
	code := attend(ctx, p, restart, func() {
		s.Log.InfoContext(ctx, "supervisor: restarting the daemon")
		syscall.Kill(p.pid, syscall.SIGHUP)
	})
	if code == ExitUnheard {
		s.updateSandbox()
		return false
	}
	switch s.previous = ""; {
	case code == ExitRestart:
		s.start = linkv1.Start_START_RESTART
	case code == ExitUpdate && version != "":
		s.start, s.previous = linkv1.Start_START_UPDATE, version
		s.updateSandbox()
	default:
		s.start = linkv1.Start_START_CRASH
		s.sweep()
		return false
	}
	return true
}

func (s *supervisor) runSandbox(ctx context.Context) (planned bool) {
	const name = "the sandbox service"
	p := s.adopt(name)
	if p == nil {
		if err := prepareSandbox(s.Paths, s.User); err != nil {
			s.Log.ErrorContext(ctx, "supervisor: preparing "+name, "err", err)
		}
		cmd := s.command("sandbox")
		s.User.Cmd(cmd)
		p = s.launch(ctx, name, cmd)
	}
	return p != nil && attend(ctx, p, nil, nil) == 0
}

// updateSandbox asks the sandbox service, which is what still runs when a daemon has ended, to end once nothing runs in it.
func (s *supervisor) updateSandbox() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for pid := range s.runs {
		syscall.Kill(pid, syscall.SIGHUP)
	}
}

func (s *supervisor) command(args ...string) *exec.Cmd {
	cmd := exec.Command(s.Paths.CurrentBinary(), args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// launch starts a process and is nil when it does not start. The lock keeps reap from the exit of a process that is not
// in runs yet.
func (s *supervisor) launch(ctx context.Context, name string, cmd *exec.Cmd, about ...any) *process {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := cmd.Start(); err != nil {
		s.Log.ErrorContext(ctx, "supervisor: starting "+name, "err", err)
		return nil
	}
	p := s.add(name, cmd.Process.Pid)
	cmd.Process.Release()
	s.Log.InfoContext(ctx, "supervisor: started "+name, append([]any{"pid", p.pid}, about...)...)
	return p
}

// adopt takes over a sandbox service that runs already, if one does. It is no child of this supervisor: one of before
// started it, or a fork (509 §3).
func (s *supervisor) adopt(name string) *process {
	pid, _ := proctree.Holder(s.Paths.join(sandboxlayout.SandboxLock))
	if pid == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	go func() {
		for syscall.Kill(pid, 0) == nil {
			time.Sleep(time.Second)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.gone(pid, -1)
	}()
	return s.add(name, pid)
}

func (s *supervisor) add(name string, pid int) *process {
	s.runs[pid] = &process{name: name, pid: pid, began: time.Now(), exit: make(chan int, 1)}
	return s.runs[pid]
}

func (s *supervisor) gone(pid, code int) {
	if p := s.runs[pid]; p != nil {
		delete(s.runs, pid)
		s.Log.Info("supervisor: "+p.name+" exited", "code", code, "ran_ms", time.Since(p.began).Milliseconds())
		p.exit <- code
	}
}

// reap waits for the children that end, until the function that it returns is called. A supervisor has more of them than
// it starts, because it is the subreaper of what they leave behind.
func (s *supervisor) reap() (stop func()) {
	ended, done := make(chan os.Signal, 1), make(chan struct{})
	signal.Notify(ended, syscall.SIGCHLD)
	go func() {
		defer close(done)
		for range ended {
			s.mu.Lock()
			for {
				var status syscall.WaitStatus
				pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
				if err != nil || pid == 0 {
					break
				}
				s.gone(pid, status.ExitStatus())
			}
			s.mu.Unlock()
		}
	}()
	return func() {
		signal.Stop(ended)
		close(ended)
		<-done
	}
}

// sweep ends what a daemon left behind. At SIGTERM a harness can still write down what it has taken.
func (s *supervisor) sweep() {
	left := s.signalLeft(syscall.SIGTERM)
	for deadline := time.Now().Add(time.Second / 2); left > 0 && time.Now().Before(deadline); left = s.signalLeft(0) {
		time.Sleep(10 * time.Millisecond)
	}
	s.signalLeft(syscall.SIGKILL)
}

// signalLeft sends a signal to everything under the supervisor but the sandbox service and what is under that, and says
// how many processes they are.
func (s *supervisor) signalLeft(sig syscall.Signal) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	left := proctree.Descendants(os.Getpid(), slices.Collect(maps.Keys(s.runs))...)
	for _, pid := range left {
		syscall.Kill(pid, sig)
	}
	return len(left)
}

// attend waits until a process has ended, does what is asked for meanwhile, and ends the process when ctx ends.
func attend(ctx context.Context, p *process, asked <-chan os.Signal, do func()) (code int) {
	for {
		select {
		case code := <-p.exit:
			return code
		case <-asked:
			do()
		case <-ctx.Done():
			return p.end()
		}
	}
}

func (p *process) end() (code int) {
	syscall.Kill(-p.pid, syscall.SIGTERM)
	select {
	case code := <-p.exit:
		return code
	case <-time.After(5 * time.Second):
		syscall.Kill(-p.pid, syscall.SIGKILL)
		return <-p.exit
	}
}

// prepareSandbox gives the sandbox service, which is not root on a machine, the lock and the directory that it writes.
func prepareSandbox(paths Paths, u *account.User) error {
	lock, log := paths.join(sandboxlayout.SandboxLock), filepath.Dir(paths.SandboxLogFile())
	err := errors.Join(os.MkdirAll(filepath.Dir(lock), 0o755), os.MkdirAll(log, 0o755))
	f, openErr := os.OpenFile(lock, os.O_RDWR|os.O_CREATE, 0o644)
	if openErr == nil {
		f.Close()
	}
	return errors.Join(err, openErr, u.Chown(lock, log))
}

// StartSupervisor starts a supervisor that outlives the caller, unless one runs. That one starts its daemon again when
// restart says so.
func StartSupervisor(paths Paths, binary string, restart bool) (said string, err error) {
	path := paths.join(sandboxlayout.SupervisorLock)
	lock, err := lockFile(path)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		if !restart {
			return "supervisor already running", nil
		}
		pid, _ := proctree.Holder(path)
		if pid == 0 {
			return "", errors.New("restart: the supervisor lock names no process")
		}
		if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
			return "", fmt.Errorf("restart: signal supervisor %d: %w", pid, err)
		}
		return "supervisor asked to restart the daemon", nil
	}
	if err != nil {
		return "", err
	}
	defer lock.Close()
	output := paths.SupervisorOutputFile()
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return "", err
	}
	if info, err := os.Stat(output); err == nil && info.Size() > 10<<20 {
		os.Rename(output, output+".1")
	}
	out, err := os.OpenFile(output, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	defer out.Close()
	cmd := exec.Command(binary, "supervise", "--"+InheritsLock)
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = out, out, []*os.File{lock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start supervisor: %w", err)
	}
	return "supervisor started", cmd.Process.Release()
}

// InheritsLock is the flag of the supervisor itself, whose file 3 is the lock that StartSupervisor took for it.
const InheritsLock = "inherits-lock"

// SupervisorLock is what a supervisor holds as long as it runs.
func SupervisorLock() *os.File {
	syscall.CloseOnExec(3)
	lock := os.NewFile(3, sandboxlayout.SupervisorLock)
	writePID(lock)
	return lock
}

func DaemonLock(paths Paths) (*os.File, error) {
	return pidLock(paths.join(sandboxlayout.DaemonLock))
}

func SandboxLock(paths Paths) (*os.File, error) {
	return pidLock(paths.join(sandboxlayout.SandboxLock))
}

func pidLock(path string) (*os.File, error) {
	lock, err := lockFile(path)
	if err == nil {
		writePID(lock)
	}
	return lock, err
}

func lockFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another process holds %s: %w", path, err)
	}
	f.Truncate(0)
	return f, nil
}

func writePID(lock *os.File) { lock.WriteString(strconv.Itoa(os.Getpid()) + "\n") }

// SwapWake writes the number of this start of the sandbox, and returns the one before it. A start that is tried again,
// with the same id, gets what its first try got. A daemon that runs is told that its sandbox was resumed. The signal is
// SIGCONT because it does nothing to a daemon that does not listen for it, which any other would end.
func SwapWake(paths Paths, wake int64, id string) (int64, error) {
	path := paths.WakeFile()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("read the wake number: %w", err)
	}
	var found, before int64
	var last string
	fmt.Sscan(string(data), &found, &before, &last)
	if id != "" && id == last {
		found = before
	}
	if err := atomicfile.Write(path, strings.NewReader(fmt.Sprintln(wake, found, id)), 0o644); err != nil {
		return 0, fmt.Errorf("write the wake number: %w", err)
	}
	if pid, _ := proctree.Holder(paths.join(sandboxlayout.DaemonLock)); pid > 0 {
		syscall.Kill(pid, syscall.SIGCONT)
	}
	return found, nil
}

// gitRuns says that a git runs in the sandbox. One in a terminal outlives a daemon, and a supervisor too.
func gitRuns(paths Paths, supervisor int) bool {
	under := proctree.Descendants(supervisor)
	if service, _ := proctree.Holder(paths.join(sandboxlayout.SandboxLock)); service > 0 {
		under = append(under, proctree.Descendants(service)...)
	}
	return slices.ContainsFunc(proctree.Snapshot(), func(p proctree.Process) bool {
		return (p.Name == "git" || strings.HasPrefix(p.Name, "git-")) && p.State != "Z" && slices.Contains(under, p.PID)
	})
}
