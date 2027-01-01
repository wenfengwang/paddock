// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	gitMajor    = 2
	gitMinor    = 38
	gitTimeout  = time.Minute
	stderrLimit = 4 << 10
)

var gitSettings = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "protocol.allow=never",
	"-c", "gc.auto=0",
	"-c", "core.protectHFS=true",
	"-c", "core.protectNTFS=true",
	"-c", "core.bigFileThreshold=8m",
	"-c", "core.fsync=none",
	"-c", "core.quotePath=false",
	"-c", "pack.threads=1",
}

var gitVersion = regexp.MustCompile(`^git version (\d+)\.(\d+)\S*`)

func findGit(ctx context.Context) (string, error) {
	need := fmt.Sprintf("paddock needs git %d.%d or newer", gitMajor, gitMinor)
	const hint = "Install it (https://git-scm.com/downloads), then start paddock again."
	bin, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("%s, and there is no git on PATH. %s", need, hint)
	}
	g := &git{bin: bin, slots: make(chan struct{}, 1)}
	out, err := g.run(ctx, command{home: os.DevNull, args: []string{"version"}, limit: 1 << 10})
	if err != nil {
		return "", fmt.Errorf("%s, and %s does not run: %w. %s", need, bin, err, hint)
	}
	version := strings.TrimSpace(string(out))
	m := gitVersion.FindStringSubmatch(version)
	if m == nil {
		return "", fmt.Errorf("%s, and %s says it is %q. %s", need, bin, version, hint)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < gitMajor || major == gitMajor && minor < gitMinor {
		return "", fmt.Errorf("%s, and %s is %s. %s", need, bin, strings.TrimPrefix(m[0], "git version "), hint)
	}
	return bin, nil
}

type git struct {
	bin   string
	slots chan struct{}
}

func newGit(bin string) *git {
	return &git{bin: bin, slots: make(chan struct{}, max(4, runtime.GOMAXPROCS(0)))}
}

type command struct {
	home   string
	env    []string
	args   []string
	in     io.Reader
	limit  int
	stderr *string
}

var errTooLong = errors.New("the output is longer than the limit")

type gitError struct {
	name   string
	code   int
	stderr string
	err    error
}

func (e *gitError) Error() string { return "git " + e.name + ": " + e.reason() }

func (e *gitError) Unwrap() error { return e.err }

func (e *gitError) reason() string {
	for line := range strings.Lines(e.stderr) {
		for _, prefix := range []string{"error: ", "fatal: "} {
			if text, ok := strings.CutPrefix(line, prefix); ok {
				return strings.TrimSpace(text)
			}
		}
	}
	first, _, _ := strings.Cut(strings.TrimSpace(e.stderr), "\n")
	return cmp.Or(first, e.err.Error())
}

var machineTroubles = []string{
	"no space left on device", "disk quota exceeded", "quota exceeded", "out of diskspace",
	"too many open files", "no file descriptors available", "cannot allocate memory", "out of memory",
	"read-only file system", "permission denied", "input/output error", "i/o error",
	"resource temporarily unavailable", "unable to create", "no such file or directory",
}

func (e *gitError) aboutContent() bool {
	if e.code <= 0 {
		return false
	}
	text := strings.ToLower(e.stderr)
	for _, t := range machineTroubles {
		if strings.Contains(text, t) {
			return false
		}
	}
	return true
}

func (g *git) run(ctx context.Context, c command) ([]byte, error) {
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	case <-ctx.Done():
		return nil, fmt.Errorf("git %s: %w", c.args[0], ctx.Err())
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, g.bin, slices.Concat(gitSettings, c.args)...)
	cmd.Dir = "/"
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + c.home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"LC_ALL=C",
	}, c.env...)
	cmd.Stdin = c.in
	stdout := &keeper{limit: c.limit, strict: true}
	stderr := &keeper{limit: stderrLimit}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if c.stderr != nil {
		*c.stderr = stderr.buf.String()
	}
	switch {
	case stdout.over:
		return stdout.buf.Bytes(), fmt.Errorf("git %s: %w", c.args[0], errTooLong)
	case err == nil:
		return stdout.buf.Bytes(), nil
	case ctx.Err() != nil:
		return nil, fmt.Errorf("git %s: %w", c.args[0], ctx.Err())
	}
	code := -1
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	}
	return stdout.buf.Bytes(), &gitError{name: c.args[0], code: code, stderr: stderr.buf.String(), err: err}
}

type keeper struct {
	buf    bytes.Buffer
	limit  int
	strict bool
	over   bool
}

func (k *keeper) Write(p []byte) (int, error) {
	room := k.limit - k.buf.Len()
	if len(p) <= room {
		return k.buf.Write(p)
	}
	k.buf.Write(p[:room])
	k.over = true
	if k.strict {
		return room, errTooLong
	}
	return len(p), nil
}
