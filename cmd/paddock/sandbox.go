// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"

	"go.paddockai.dev/paddock"
)

var sandboxCommands = []command{
	{"exec AGENT [--cwd DIR] [--timeout SECONDS] -- COMMAND [ARG]...",
		"Runs COMMAND in the agent's sandbox, not through a shell, and streams its output; paddock exits with its exit code.", remote, execute},
	{"terminal AGENT [ID]",
		"Opens the terminal ID, or a new one, and attaches this terminal to it. The terminal keeps running in the sandbox\n" +
			"after you detach with Ctrl-] or close this one; paddock terminal AGENT ID reattaches it. A dropped connection\n" +
			"reattaches on its own and redraws the screen.", remote, terminal},
	{"files watch AGENT [PATH]",
		"Prints the changes to the files under PATH, relative to the workspace or absolute, until Ctrl-C; resync means\n" +
			"read again what you show. It never wakes the sandbox.", remote,
		func(c *call) error {
			return follow(c, c.Agent(c.args[0]).Files.Watch(c.ctx, c.arg(1)), func(e paddock.FileWatchEvent) string {
				switch {
				case e.Resync:
					return "resync"
				case e.Change.To != nil:
					return fmt.Sprintf("%s %s -> %s", e.Change.Change, e.Change.Path, *e.Change.To)
				}
				return fmt.Sprintf("%s %s", e.Change.Change, e.Change.Path)
			})
		}},
}

func execute(c *call) error {
	req := paddock.ExecRequest{Command: c.args[1:], Cwd: optional(c.value("cwd"))}
	if seconds := c.number("timeout"); seconds > 0 {
		req.TimeoutSeconds = paddock.Ptr(int32(seconds))
	}
	for f, err := range c.Agent(c.args[0]).Exec.Stream(c.ctx, req) {
		if err != nil {
			return err
		}
		switch f.Kind {
		case paddock.ExecFrameStdout:
			io.WriteString(c.stdout, f.Data)
		case paddock.ExecFrameStderr:
			io.WriteString(c.stderr, f.Data)
		case paddock.ExecFrameExit:
			if f.Exit.ExitCode != nil {
				return exitCode(*f.Exit.ExitCode)
			}
			fmt.Fprintf(c.stderr, "paddock exec: the command ended with %s\n", orDash(f.Exit.Signal))
			return exitCode(1)
		}
	}
	return nil
}

func newTerminalID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "cli-" + hex.EncodeToString(b[:])
}

const detachKey = 0x1d

func terminal(c *call) error {
	agent, id := c.Agent(c.args[0]), c.arg(1)
	var open paddock.OpenTerminalRequest
	out, isFile := c.stdout.(*os.File)
	in, inFile := c.stdin.(*os.File)
	if isFile && isTerminal(out) {
		if w, h, err := term.GetSize(int(out.Fd())); err == nil {
			open.Cols, open.Rows = paddock.Ptr(int32(w)), paddock.Ptr(int32(h))
		}
	}
	if id == "" {
		id = newTerminalID()
		fmt.Fprintf(c.stderr, "terminal %s; detach with Ctrl-], reattach with paddock terminal %s %s\r\n", id, agent.ID, id)
	}
	if _, err := agent.Terminals.Open(c.ctx, id, open); err != nil {
		var apiErr *paddock.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != paddock.ErrorCodeConflict {
			return err
		}
	}
	conn, err := agent.Terminals.Attach(c.ctx, id)
	if err != nil {
		return err
	}
	defer conn.Close()
	if inFile && isTerminal(in) {
		state, err := term.MakeRaw(int(in.Fd()))
		if err != nil {
			return fmt.Errorf("raw mode: %w", err)
		}
		defer term.Restore(int(in.Fd()), state)
	}
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	if isFile {
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-winch:
					if w, h, err := term.GetSize(int(out.Fd())); err == nil {
						conn.Resize(ctx, int32(w), int32(h))
					}
				}
			}
		}()
	}
	go func() {
		defer cancel()
		buf := make([]byte, 4096)
		for {
			n, err := c.stdin.Read(buf)
			typed, _, detached := bytes.Cut(buf[:n], []byte{detachKey})
			if len(typed) > 0 && conn.Write(ctx, typed) != nil || detached || err != nil {
				return
			}
		}
	}()
	for {
		f, err := conn.Next(ctx)
		if errors.Is(err, io.EOF) || err != nil && ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		switch f.Kind {
		case paddock.TerminalExited:
			if f.ExitCode == nil {
				return nil
			}
			return exitCode(*f.ExitCode)
		case paddock.TerminalConnectionState:
			if f.State == paddock.ConnectionReconnecting {
				fmt.Fprint(c.stderr, "\r\n[reconnecting]\r\n")
			} else {
				fmt.Fprint(c.stdout, "\x1b[H\x1b[2J")
			}
			continue
		}
		if _, err := c.stdout.Write(f.Data); err != nil {
			return err
		}
	}
}
