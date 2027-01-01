// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"go.paddockai.dev/harness/core"
)

type server struct {
	session *Session
	id      string // of the last command
	turn    string // that it started and whose event, its reply, is not written yet
}

func Serve(ctx context.Context, in io.Reader, out io.Writer, configure func(*Config) error) (err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	var s server
	defer func() {
		cancel(nil)
		if s.session != nil {
			if closeErr := s.session.Close(); err == nil && closeErr != nil && closeErr != io.EOF {
				err = fmt.Errorf("close harness session: %w", closeErr)
			}
		}
	}()
	commands := make(chan Command)
	go readCommands(ctx, cancel, in, commands)
	enc := json.NewEncoder(out)
	for ctx.Err() == nil {
		input := commands
		if s.turn != "" {
			input = nil
		}
		var events <-chan core.Event
		if s.session != nil {
			events = s.session.Events()
		}
		var f Frame
		select {
		case <-ctx.Done():
			continue
		case c := <-input:
			reply, cmdErr := s.command(ctx, c, configure)
			if s.turn != "" {
				continue
			}
			if cmdErr != nil {
				reply = Frame{Error: cmdErr.Error(), Lost: errors.Is(cmdErr, core.ErrConversationLost), Refused: errors.Is(cmdErr, core.ErrRefused)}
			}
			reply.ID = c.ID
			f = reply
		case e, ok := <-events:
			if !ok {
				if ctx.Err() != nil {
					continue
				}
				return nil
			}
			f = s.event(e)
		}
		if err := enc.Encode(f); err != nil {
			return fmt.Errorf("write harness frame: %w", err)
		}
	}
	if cause := context.Cause(ctx); cause != io.EOF {
		return fmt.Errorf("serve harness: %w", cause)
	}
	return nil
}

func readCommands(ctx context.Context, cancel context.CancelCauseFunc, in io.Reader, commands chan<- Command) {
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var c Command
			if err := json.Unmarshal(line, &c); err != nil {
				cancel(fmt.Errorf("decode harness command: %w", err))
				return
			}
			if c.ID == "" {
				cancel(errors.New("harness command requires an id"))
				return
			}
			select {
			case commands <- c:
			case <-ctx.Done():
				return
			}
		}
		if err != nil {
			cancel(err)
			return
		}
	}
}

func (s *server) event(e core.Event) Frame {
	f := Frame{Event: &e}
	if _, started := e.Data.(core.TurnStarted); started && e.ThreadID == core.MainThreadID && e.TurnID == s.turn {
		f.ID, s.turn = s.id, ""
	}
	return f
}

func (s *server) command(ctx context.Context, c Command, configure func(*Config) error) (Frame, error) {
	if s.session == nil {
		if c.Op != "open" || c.Config == nil {
			return Frame{}, core.ErrRefused
		}
		if configure != nil {
			if err := configure(c.Config); err != nil {
				return Frame{}, fmt.Errorf("configure harness: %w", err)
			}
		}
		session, err := Open(ctx, *c.Config)
		if err != nil {
			return Frame{}, err
		}
		s.session = session
		snapshot, err := session.Snapshot()
		return Frame{Snapshot: &snapshot, Servers: session.Servers(), Files: session.Files()}, err
	}
	s.id = c.ID
	var err error
	switch c.Op {
	case "set":
		err = s.session.Set(c.Model, c.Effort)
	case "start":
		s.turn, err = s.session.Start(c.TurnID, c.Messages)
	case "compact":
		s.turn, err = s.session.Compact(c.TurnID)
	case "deliver":
		if len(c.Messages) != 1 {
			return Frame{}, core.ErrRefused
		}
		err = s.session.Deliver(c.TurnID, c.Messages[0])
	case "answer":
		err = s.session.Answer(c.TurnID, c.RequestID, c.Answers)
	case "stop":
		err = s.session.StopTurn(c.TurnID)
	case "stop_thread":
		err = s.session.StopThread(c.ThreadID)
	case "stop_task":
		err = s.session.StopTask(c.TaskID)
	case "snapshot":
		snapshot, err := s.session.Snapshot()
		return Frame{Snapshot: &snapshot}, err
	default:
		err = core.ErrRefused
	}
	return Frame{}, err
}
