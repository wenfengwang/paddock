// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/paddock"
)

func TestSandboxPrimitives(t *testing.T) {
	s := setup(t)
	t.Parallel()
	c := s.c
	l := createAgent(t, s, "sandbox", nil)
	ctx := ctxFor(t, 5*time.Minute)
	dir := "e2e-" + run

	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	changes := make(chan paddock.FileWatchEvent, 64)
	go func() {
		defer close(changes)
		for ev, err := range c.Agent(l.id).Files.Watch(watchCtx, "") {
			if err != nil {
				return
			}
			select {
			case changes <- ev:
			case <-watchCtx.Done():
				return
			}
		}
	}()

	res, err := c.Agent(l.id).Exec.Run(ctx, paddock.ExecRequest{Command: []string{"sh", "-c", "mkdir -p " + dir + " && printf hello > " + dir + "/a.txt && cat " + dir + "/a.txt"}})
	if err != nil || res.ExitCode == nil || *res.ExitCode != 0 || res.Stdout != "hello" {
		t.Fatalf("exec %+v %v", res, err)
	}
	if b, err := c.Agent(l.id).Files.Read(ctx, dir+"/a.txt", paddock.ReadOptions{}); err != nil || string(b.Data) != "hello" {
		t.Fatalf("the file exec wrote: %+v %v", b, err)
	}
	var out strings.Builder
	var exit *paddock.ExecExit
	for f, err := range c.Agent(l.id).Exec.Stream(ctx, paddock.ExecRequest{Command: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}}) {
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString(string(f.Kind) + ":" + f.Data)
		exit = f.Exit
	}
	if exit == nil || exit.ExitCode == nil || *exit.ExitCode != 3 || !strings.Contains(out.String(), "stdout:out\n") || !strings.Contains(out.String(), "stderr:err\n") {
		t.Fatalf("streamed exec %q %+v", out.String(), exit)
	}

	root := "/home/user/workspace/" + dir + "/"
	seen := map[string]bool{}
	watched := func(want ...string) {
		t.Helper()
		timeout := time.After(time.Minute)
		for _, w := range want {
			for !seen[w] {
				select {
				case ev, ok := <-changes:
					if !ok {
						t.Fatalf("the watch ended; saw %v", seen)
					}
					if ev.Resync {
						seen["resync"] = true
					}
					if ev.Change != nil && strings.HasPrefix(ev.Change.Path, root) {
						seen[strings.TrimPrefix(ev.Change.Path, root)] = true
					}
				case <-timeout:
					t.Fatalf("the watch saw %v, want %v", seen, want)
				}
			}
		}
	}
	watched("resync")

	pty, err := c.Agent(l.id).Terminals.Open(ctx, "e2e", paddock.OpenTerminalRequest{Command: []string{"bash", "--norc", "-i"}})
	if err != nil || pty.State != paddock.TerminalStateRunning {
		t.Fatalf("open a PTY %+v %v", pty, err)
	}
	conn, err := c.Agent(l.id).Terminals.Attach(ctx, "e2e")
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Resize(ctx, 100, 30); err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, []byte("echo pty-$((40+2)) > "+dir+"/pty.txt; cat "+dir+"/pty.txt\n")); err != nil {
		t.Fatal(err)
	}
	var screen strings.Builder
	for !strings.Contains(screen.String(), "pty-42") {
		f, err := conn.Next(ctx)
		if err != nil {
			t.Fatalf("PTY output %q: %v", screen.String(), err)
		}
		if f.Kind == paddock.TerminalOutput {
			screen.Write(f.Data)
		}
	}
	conn.Close()
	if err := c.Agent(l.id).Terminals.Close(ctx, "e2e"); err != nil {
		t.Fatal(err)
	}
	_, err = c.Agent(l.id).Terminals.Get(ctx, "e2e")
	wantCode(t, "a closed PTY", err, paddock.ErrorCodeNotFound)

	if _, err := c.Agent(l.id).Files.Write(ctx, dir+"/written.txt", strings.NewReader("from the files API")); err != nil {
		t.Fatal(err)
	}
	watched("pty.txt", "written.txt")
	stopWatch()
	if err := c.Agent(l.id).Files.Delete(ctx, dir, true); err != nil {
		t.Fatal(err)
	}
}

func TestNarrowedToken(t *testing.T) {
	s := setup(t)
	t.Parallel()
	c := s.c
	l := createAgent(t, s, "token", nil)
	ctx := ctxFor(t, 2*time.Minute)
	mineRes, err := c.Agent(l.id).Sessions.Create(ctx, paddock.CreateSessionRequest{Harness: paddock.Ptr("claude-code")})
	if err != nil {
		t.Fatal(err)
	}
	mine := mineRes.Session
	otherRes, err := c.Agent(l.id).Sessions.Create(ctx, paddock.CreateSessionRequest{Harness: paddock.Ptr("codex")})
	if err != nil {
		t.Fatal(err)
	}
	other := otherRes.Session
	tok, err := s.p.Tokens.Create(ctx, paddock.CreateClientTokenRequest{TTLSeconds: paddock.Ptr(int64(600)), Session: &mine.ID,
		Author: paddock.Author{ID: "usr_e2e", Name: paddock.Ptr("e2e")}, Grants: []paddock.Grant{paddock.GrantSessionsManage}})
	if err != nil || tok.Session == nil || *tok.Session != mine.ID {
		t.Fatalf("token %+v %v", tok, err)
	}
	b, err := paddock.NewClient(paddock.Options{BaseURL: s.ingress.String(), Credential: tok.Token})
	if err != nil {
		t.Fatal(err)
	}

	if a, err := b.Agent(l.id).Get(ctx); err != nil || a.ID != l.id {
		t.Fatalf("the agent through the token: %+v %v", a, err)
	}
	if got, err := b.Session(mine.ID).Get(ctx); err != nil || got.ID != mine.ID {
		t.Fatalf("its session through the token: %+v %v", got, err)
	}
	_, err = b.Session(other.ID).Get(ctx)
	wantCode(t, "another session through the token", err, paddock.ErrorCodeNotFound)
	list, err := b.Agent(l.id).Sessions.ListPage(ctx, paddock.AgentSessionListOptions{})
	if err != nil || len(list.Data) != 1 || list.Data[0].ID != mine.ID {
		t.Fatalf("the agent's sessions through the token: %+v %v", list, err)
	}
	_, err = b.Project(s.p.ID).Sessions.ListPage(ctx, paddock.SessionListOptions{})
	wantCode(t, "the project's sessions through the token", err, paddock.ErrorCodeForbidden)
	_, err = b.Agent(l.id).Events.ListPage(ctx, paddock.EventListOptions{Limit: 1000})
	wantCode(t, "the raw events through the token", err, paddock.ErrorCodeForbidden)

	if _, err := b.Session(mine.ID).Update(ctx, paddock.UpdateMetadataRequest{Metadata: map[string]any{"by": "token"}}); err != nil {
		t.Fatalf("its session's metadata through the token: %v", err)
	}
	if r, err := b.Session(mine.ID).Send(ctx, paddock.SessionMessage{Text: "hi"}); err != nil || r.SessionID != mine.ID {
		t.Fatalf("a send to its session through the token: %+v %v", r, err)
	}
	_, err = b.Session(other.ID).Send(ctx, paddock.SessionMessage{Text: "hi"})
	wantCode(t, "a send to another session", err, paddock.ErrorCodeForbidden)
	_, err = b.Agent(l.id).Sessions.Create(ctx, paddock.CreateSessionRequest{Harness: paddock.Ptr("claude-code"), Message: &paddock.SessionMessage{Text: "hi"}})
	wantCode(t, "a create through a narrowed token", err, paddock.ErrorCodeForbidden)
	_, err = b.Agent(l.id).Exec.Run(ctx, paddock.ExecRequest{Command: []string{"true"}})
	wantCode(t, "exec through the token", err, paddock.ErrorCodeForbidden)
	_, err = b.Project(s.p.ID).Tokens.Create(ctx, paddock.CreateClientTokenRequest{TTLSeconds: paddock.Ptr(int64(60)), Agents: []string{l.id},
		Author: paddock.Author{ID: "usr_e2e"}})
	wantCode(t, "a token through the token", err, paddock.ErrorCodeForbidden)
}
