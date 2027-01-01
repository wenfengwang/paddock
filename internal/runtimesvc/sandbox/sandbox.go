// SPDX-License-Identifier: AGPL-3.0-only

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

type Provider interface {
	Create(ctx context.Context, req CreateRequest) (id string, err error)
	List(ctx context.Context, metadata map[string]string) (ids []string, err error)
	KeepAlive(ctx context.Context, id string) (Sandbox, error)
	Resume(ctx context.Context, id string) (Resumed, error)
	Pause(ctx context.Context, id string) error
	Reboot(ctx context.Context, id string) error
	Kill(ctx context.Context, id string) error

	Check(ctx context.Context, id string) error
	Inject(ctx context.Context, id string, s Secrets) (Secrets, error)
	Upload(ctx context.Context, id string, data []byte) (path string, err error)
	RunRoot(ctx context.Context, id, script string) (RunResult, error)

	Connect(ctx context.Context, id string) (net.Conn, error)

	Close()
}

// CreateRequest asks for a sandbox. The same Key gives the same one.
type CreateRequest struct {
	Image    string
	Metadata map[string]string
	Key      string
}

type Sandbox struct {
	State     State
	Reported  string
	RunEnd    time.Time
	VCPUs     *float64
	MemoryGiB *float64
}

// Matches says whether a sandbox's metadata holds every wanted key with its value.
func Matches(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

// Resumed: Env are variables for the daemon, NAME=value. One whose value is a path counts only where the sandbox has it.
type Resumed struct {
	Env       []string
	VCPUs     *float64
	MemoryGiB *float64
}

type State string

const (
	StateRunning State = "running"
	StatePaused  State = "paused"
)

type RunResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

func (r RunResult) Failed() error {
	if r.ExitCode == 0 {
		return nil
	}
	return fmt.Errorf("exit %d: %s", r.ExitCode, strings.TrimSpace(r.Stderr))
}

const MaxOutput = 1 << 20

var ErrOutput = errors.New("the command printed more than 1 MiB")

// Output holds what a command prints on one stream. The command may print more than MaxOutput and end by itself, but it
// has no Result then.
type Output struct {
	text strings.Builder
	over bool
}

func (o *Output) Write(p []byte) (int, error) {
	o.over = o.over || o.text.Len()+len(p) > MaxOutput
	if !o.over {
		o.text.Write(p)
	}
	return len(p), nil
}

func Result(exitCode int, stdout, stderr *Output) (RunResult, error) {
	if stdout.over || stderr.over {
		return RunResult{}, ErrOutput
	}
	return RunResult{ExitCode: exitCode, Stdout: stdout.text.String(), Stderr: stderr.text.String()}, nil
}

type Secrets struct {
	Credentials []Credential
	Bound       []BoundSecret
}

type Credential struct {
	Audience string
	Host     string
	Token    string
	Injected bool
}

type BoundSecret struct {
	Name    string
	Value   string
	Headers []BoundHeader
}

type BoundHeader struct {
	Host        string
	Header      string
	Auth        string
	Username    string
	HeaderValue string
	Injected    bool
}

var ErrNotFound = errors.New("the sandbox provider has no such sandbox")

// Refused is an answer that stays the same until somebody changes the configuration, the account or a release. Reason
// says it to people, Err to the operator; Field is the part of the configuration to look at, if one is known.
type Refused struct {
	Field  string
	Reason string
	Err    error
}

func (r *Refused) Error() string {
	if r.Err == nil {
		return r.Reason
	}
	return r.Err.Error()
}

func (r *Refused) Unwrap() error { return r.Err }

// Reason says why another try would not help. It is empty when one may.
func Reason(err error) string {
	if r, ok := errors.AsType[*Refused](err); ok {
		return r.Reason
	}
	return ""
}
