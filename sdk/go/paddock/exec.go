// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"strings"
)

// Exec runs commands in an agent's sandbox. An exec runs once per request,
// so it is sent once and never retried.
type Exec struct{ handle }

func newExec(agent handle) *Exec { return &Exec{agent.below("exec")} }

// ExecResult is what a command gave and how it ended. Each output is cut at
// 1 MiB; Truncated says that one of them was.
type ExecResult struct {
	ExecExit
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

const maxCollected = 1 << 20

func collected(out *strings.Builder) string {
	return strings.ToValidUTF8(out.String()[:min(out.Len(), maxCollected)], "")
}

// Run runs a command, waits for it and returns its collected output.
func (e *Exec) Run(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	var stdout, stderr strings.Builder
	for f, err := range e.Stream(ctx, req) {
		switch {
		case err != nil:
			return nil, err
		case f.Kind == ExecFrameStdout && stdout.Len() <= maxCollected:
			stdout.WriteString(f.Data)
		case f.Kind == ExecFrameStderr && stderr.Len() <= maxCollected:
			stderr.WriteString(f.Data)
		case f.Exit != nil:
			r := &ExecResult{ExecExit: *f.Exit, Stdout: collected(&stdout), Stderr: collected(&stderr)}
			r.Truncated = len(r.Stdout) < stdout.Len() || len(r.Stderr) < stderr.Len()
			return r, nil
		}
	}
	return nil, ctx.Err()
}

// ExecFrameKind is the kind of a frame of a streamed exec.
type ExecFrameKind string

// The frames of a streamed exec.
const (
	ExecFrameStdout ExecFrameKind = "stdout"
	ExecFrameStderr ExecFrameKind = "stderr"
	// ExecFrameExit is the last frame.
	ExecFrameExit  ExecFrameKind = "exit"
	execFrameError ExecFrameKind = "error"
)

// ExecFrame is one frame of a streamed exec: output as it arrives, as
// text, and last its exit.
type ExecFrame struct {
	Kind ExecFrameKind
	Data string
	Exit *ExecExit
}

// Stream runs a command and yields its output as it arrives, then its
// exit. Ending the loop or cancelling ctx closes the connection, which
// kills the command. The server sends a comment every 15 seconds; a
// connection silent for 45 has gone, and ends the stream with a
// ConnectionError.
func (e *Exec) Stream(ctx context.Context, req ExecRequest) iter.Seq2[ExecFrame, error] {
	return func(yield func(ExecFrame, error) bool) {
		b, err := marshal(req)
		if err != nil {
			yield(ExecFrame{}, fmt.Errorf("paddock: encode exec: %w", err))
			return
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		resp, err := e.t.open(ctx, request{method: http.MethodPost, path: e.route, body: b, contentType: "application/json",
			header: http.Header{"Accept": {"text/event-stream"}}})
		if err != nil {
			yield(ExecFrame{}, err)
			return
		}
		defer resp.Body.Close()
		frames := newSSEReader(&liveReader{resp.Body, e.t.streamIdle, cancel})
		for {
			ev, err := frames.next()
			if err != nil {
				yield(ExecFrame{}, &ConnectionError{Err: fmt.Errorf("the exec stream ended before its exit: %w", err)})
				return
			}
			f := ExecFrame{Kind: ExecFrameKind(ev.event)}
			switch f.Kind {
			case ExecFrameStdout, ExecFrameStderr:
				var o ExecOutput
				err = json.Unmarshal(ev.data, &o)
				f.Data = o.Data
			case ExecFrameExit:
				f.Exit = new(ExecExit)
				err = json.Unmarshal(ev.data, f.Exit)
			case execFrameError:
				var e ExecError
				if err = json.Unmarshal(ev.data, &e); err == nil {
					se := streamError(e.Error)
					se.Status = int(e.Status)
					yield(ExecFrame{}, se)
					return
				}
			default:
				continue
			}
			if err != nil {
				yield(ExecFrame{}, fmt.Errorf("paddock: exec: decode %s frame: %w", ev.event, err))
				return
			}
			if !yield(f, nil) || f.Kind == ExecFrameExit {
				return
			}
		}
	}
}
