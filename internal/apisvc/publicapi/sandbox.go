// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

const maxExecTimeout = 3600

// sandboxError is what the API says of an error that the sandbox of an agent, or the way to it, has given.
func (s *Service) sandboxError(ctx context.Context, agentID, field, what string, err error) error {
	if e := sandboxerr.Map(ctx, s.Runtime, agentID, err); e != nil {
		return e
	}
	return awakeError(field, what, err)
}

// peekError is sandboxError for a call that does not wake the sandbox.
func (s *Service) peekError(ctx context.Context, agentID, field, what string, err error) error {
	switch status.Code(err) {
	case codes.FailedPrecondition, codes.Unavailable, codes.DeadlineExceeded, codes.Aborted:
		switch sandboxerr.State(ctx, s.Runtime, agentID) {
		case "lost":
			return sandboxerr.Lost()
		case "sleeping", "":
			return apierror.Unavailable("sleeping", "the sandbox is not awake")
		}
	}
	return awakeError(field, what, err)
}

func awakeError(field, what string, err error) error {
	st := status.Convert(err)
	switch st.Code() {
	case codes.FailedPrecondition:
		return apierror.Invalid(field, "%s", st.Message())
	case codes.AlreadyExists:
		return apierror.Conflict("terminal_exists", "%s", st.Message())
	case codes.ResourceExhausted:
		return apierror.New(http.StatusTooManyRequests, "rate_limited", "", "%s", st.Message())
	case codes.Unimplemented:
		return apierror.Unsupported("%s", st.Message())
	case codes.Unavailable, codes.Canceled, codes.DeadlineExceeded, codes.Aborted:
		return fmt.Errorf("%w: %w", apierror.Unavailable("disconnected", "the sandbox cannot be reached"), err)
	}
	return fromStatus(err, field, what)
}

// ready waits until a stream has begun: one that is refused ends without a header.
func ready(stream grpc.ClientStream) error {
	header, err := stream.Header()
	if err == nil && header == nil {
		err = stream.RecvMsg(&emptypb.Empty{})
	}
	return err
}

func checkCwd(cwd string) error {
	_, err := parsePath("cwd", cwd, false)
	return err
}

func (s *Service) Exec(in *publicv1.ExecAgentRequest, out grpc.ServerStreamingServer[publicv1.ExecFrame]) error {
	ctx, b := out.Context(), in.GetBody()
	switch {
	case len(b.GetCommand()) == 0 || b.GetCommand()[0] == "":
		return apierror.Invalid("command", "a command is required")
	case b.TimeoutSeconds != nil && (b.GetTimeoutSeconds() < 1 || b.GetTimeoutSeconds() > maxExecTimeout):
		return apierror.Invalid("timeoutSeconds", "a timeout is 1 to %d seconds", maxExecTimeout)
	}
	if err := checkCwd(b.GetCwd()); err != nil {
		return err
	}
	stream, err := s.Runtime.Exec(ctx, &svcv1.ExecRequest{AgentId: in.GetAgentId(), Command: b.GetCommand(), Cwd: b.Cwd, Env: b.GetEnv(),
		Stdin: b.Stdin, TimeoutSeconds: b.TimeoutSeconds})
	if err == nil {
		err = ready(stream)
	}
	if err != nil {
		return s.sandboxError(ctx, in.GetAgentId(), "cwd", "no such command", err)
	}
	if err := out.SendHeader(nil); err != nil {
		return err
	}
	for {
		f, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			err = status.Error(codes.Unavailable, "the command's output ended before its exit")
		}
		if err != nil {
			err = s.sandboxError(ctx, in.GetAgentId(), "command", "no such command", err)
			e := route.AsError(err)
			return errors.Join(err, out.Send(&publicv1.ExecFrame{Frame: &publicv1.ExecFrame_Error{Error: &publicv1.ExecError{Status: int32(e.Status), Error: e.Proto()}}}))
		}
		frame := &publicv1.ExecFrame{}
		switch x := f.GetFrame().(type) {
		case *svcv1.ExecFrame_Stdout:
			frame.Frame = &publicv1.ExecFrame_Stdout{Stdout: &publicv1.ExecOutput{Data: x.Stdout}}
		case *svcv1.ExecFrame_Stderr:
			frame.Frame = &publicv1.ExecFrame_Stderr{Stderr: &publicv1.ExecOutput{Data: x.Stderr}}
		case *svcv1.ExecFrame_Exit:
			return out.Send(&publicv1.ExecFrame{Frame: &publicv1.ExecFrame_Exit{Exit: &publicv1.ExecExit{ExitCode: x.Exit.ExitCode, Signal: x.Exit.Signal, DurationMs: x.Exit.GetDurationMs()}}})
		}
		if err := out.Send(frame); err != nil {
			return err
		}
	}
}

var terminalIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func checkTerminalID(id string) error {
	if !terminalIDRE.MatchString(id) {
		return apierror.Invalid("terminalId", "a terminal id is 1 to 64 of [A-Za-z0-9_-]")
	}
	return nil
}

func terminal(p *svcv1.Pty) *publicv1.Terminal {
	out := &publicv1.Terminal{Id: p.GetId(), Command: p.GetCommand(), Cwd: p.GetCwd(), Cols: p.GetCols(), Rows: p.GetRows(),
		State: p.GetState(), ExitCode: p.ExitCode, Attached: p.GetAttached() > 0, CreatedAt: corejson.FormatTime(p.GetCreatedAt().AsTime())}
	if f := p.GetForeground(); f != nil {
		out.Foreground = &publicv1.TerminalProcess{Pid: f.GetPid(), Name: f.GetName()}
	}
	return out
}

func (s *Service) OpenTerminal(ctx context.Context, in *publicv1.OpenTerminalAgentRequest) (*publicv1.Terminal, error) {
	b := in.GetBody()
	if err := checkTerminalID(in.GetTerminalId()); err != nil {
		return nil, err
	}
	for field, n := range map[string]*int32{"cols": b.Cols, "rows": b.Rows} {
		if n != nil && *n < 1 {
			return nil, apierror.Invalid(field, "%s is at least 1", field)
		}
	}
	if err := checkCwd(b.GetCwd()); err != nil {
		return nil, err
	}
	p, err := s.Runtime.OpenPty(ctx, &svcv1.OpenPtyRequest{AgentId: in.GetAgentId(), Id: in.GetTerminalId(), Command: b.GetCommand(), Cwd: b.Cwd,
		Env: b.GetEnv(), Cols: b.GetCols(), Rows: b.GetRows()})
	if err != nil {
		return nil, s.sandboxError(ctx, in.GetAgentId(), "cwd", "no such command", err)
	}
	return terminal(p), nil
}

func (s *Service) ListTerminals(ctx context.Context, in *publicv1.ListTerminalsRequest) (*publicv1.TerminalList, error) {
	list, err := s.Runtime.ListPtys(ctx, &svcv1.ListPtysRequest{AgentId: in.GetAgentId()})
	if err != nil {
		return nil, s.peekError(ctx, in.GetAgentId(), "", "no such agent", err)
	}
	out := &publicv1.TerminalList{}
	for _, p := range list.GetPtys() {
		out.Data = append(out.Data, terminal(p))
	}
	return out, nil
}

func (s *Service) GetTerminal(ctx context.Context, in *publicv1.GetTerminalRequest) (*publicv1.Terminal, error) {
	if err := checkTerminalID(in.GetTerminalId()); err != nil {
		return nil, err
	}
	p, err := s.Runtime.GetPty(ctx, &svcv1.GetPtyRequest{AgentId: in.GetAgentId(), Id: in.GetTerminalId()})
	if err != nil {
		return nil, s.peekError(ctx, in.GetAgentId(), "terminalId", "no such terminal", err)
	}
	return terminal(p), nil
}

func (s *Service) CloseTerminal(ctx context.Context, in *publicv1.CloseTerminalRequest) (*emptypb.Empty, error) {
	if err := checkTerminalID(in.GetTerminalId()); err != nil {
		return nil, err
	}
	if _, err := s.Runtime.ClosePty(ctx, &svcv1.ClosePtyRequest{AgentId: in.GetAgentId(), Id: in.GetTerminalId()}); err != nil {
		return nil, s.sandboxError(ctx, in.GetAgentId(), "terminalId", "no such terminal", err)
	}
	return &emptypb.Empty{}, nil
}

func (s *Service) AttachTerminal(client grpc.BidiStreamingServer[publicv1.TerminalClientFrame, publicv1.TerminalServerFrame]) error {
	ctx, cancel := context.WithCancelCause(client.Context())
	defer cancel(nil)
	agentID, id := route.Of(ctx).Agent, route.Of(ctx).Param("terminal_id")
	if err := checkTerminalID(id); err != nil {
		return err
	}
	stream, err := s.Runtime.AttachPty(ctx)
	if err == nil {
		err = stream.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{AgentId: agentID, Id: id}}})
	}
	if err == nil {
		err = ready(stream)
	}
	if err != nil {
		return s.sandboxError(ctx, agentID, "terminalId", "no such terminal", err)
	}
	if err := client.SendHeader(nil); err != nil {
		return err
	}
	go func() {
		for {
			in, err := ptyInput(client)
			if err == nil {
				err = stream.Send(in)
			}
			if err != nil {
				cancel(err)
				return
			}
		}
	}()
	for {
		out, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return cmp.Or(context.Cause(ctx), err)
		}
		frame := &publicv1.TerminalServerFrame{Frame: &publicv1.TerminalServerFrame_Output{Output: out.GetData()}}
		if exit := out.GetExit(); exit != nil {
			frame.Frame = &publicv1.TerminalServerFrame_Exit{Exit: &publicv1.TerminalExit{ExitCode: exit.ExitCode}}
		}
		if err := client.Send(frame); err != nil {
			return err
		}
	}
}

func ptyInput(client grpc.BidiStreamingServer[publicv1.TerminalClientFrame, publicv1.TerminalServerFrame]) (*svcv1.PtyInput, error) {
	in, err := client.Recv()
	if err != nil {
		return nil, err
	}
	size := in.GetResize()
	switch {
	case size == nil:
		return &svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: in.GetInput()}}, nil
	case size.GetCols() < 1 || size.GetRows() < 1:
		return nil, apierror.Invalid("resize", "cols and rows are at least 1")
	}
	return &svcv1.PtyInput{Input: &svcv1.PtyInput_Resize{Resize: &svcv1.PtyResize{Cols: size.GetCols(), Rows: size.GetRows()}}}, nil
}

func (s *Service) WatchFiles(in *publicv1.WatchRequest, out grpc.ServerStreamingServer[publicv1.WatchFrame]) error {
	dir, err := parsePath("path", in.GetPath(), false)
	if err != nil {
		return err
	}
	stream, err := s.Runtime.Watch(out.Context(), &svcv1.WatchRequest{AgentId: in.GetAgentId(), Path: dir})
	if err == nil {
		err = ready(stream)
	}
	if err != nil {
		return s.sandboxError(out.Context(), in.GetAgentId(), "path", "no such agent or directory", err)
	}
	if err := out.SendHeader(nil); err != nil {
		return err
	}
	for {
		f, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		frame := &publicv1.WatchFrame{Frame: &publicv1.WatchFrame_Resync{Resync: &publicv1.WatchResync{}}}
		if ch := f.GetChange(); ch != nil {
			frame.Frame = &publicv1.WatchFrame_Change{Change: &publicv1.WatchChange{Path: ch.GetPath(), Change: ch.GetKind(), To: ch.To}}
		}
		if err := out.Send(frame); err != nil {
			return err
		}
	}
}
