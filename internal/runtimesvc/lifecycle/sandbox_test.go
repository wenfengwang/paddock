// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle/sandboxfake"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/sandboxsvc"
)

func (e *env) writeFile(path, content string) error {
	w, err := e.rt.WriteFile(e.ctx)
	if err != nil {
		return err
	}
	if err := w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Header{Header: &svcv1.WriteFileHeader{AgentId: e.agent, Path: path}}}); err != nil {
		return err
	}
	if err := w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Data{Data: []byte(content)}}); err != nil {
		return err
	}
	_, err = w.CloseAndRecv()
	return err
}

func (e *env) readFile(path string) (string, error) {
	r, err := e.rt.ReadFile(e.ctx, &svcv1.ReadFileRequest{AgentId: e.agent, Path: path})
	if err != nil {
		return "", err
	}
	var out []byte
	for {
		c, err := r.Recv()
		if errors.Is(err, io.EOF) {
			return string(out), nil
		}
		if err != nil {
			return "", err
		}
		out = append(out, c.GetData()...)
	}
}

func (e *env) sandbox() *sandboxfake.Sandbox {
	return e.sandboxes.Sandbox(e.record().SandboxID)
}

// sleepsLater says that nothing keeps the sandbox any more once the request that used it is over.
func (e *env) sleepsLater() {
	e.t.Helper()
	e.clock.Advance(15 * time.Second)
	e.sleep()
}

func code(err error) codes.Code { return status.Code(err) }

func (e *env) await(desc string, ok func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(wait)
	for !ok() {
		if time.Now().After(deadline) {
			e.t.Fatal(desc)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFileOperationDuringAPause(t *testing.T) {
	for _, mk := range []func(*testing.T) *kit{e2bKit, instaboxKit} {
		k := mk(t)
		t.Run(k.name, func(t *testing.T) {
			e := newEnv(t, k)
			e.wake(ids.New("evt"))
			k.pauseGate = make(chan struct{})
			if err := e.svc.Sleep(e.ctx, e.agent); err != nil {
				t.Fatal(err)
			}
			<-k.paused
			done := make(chan error, 1)
			go func() { done <- e.writeFile("/home/user/workspace/note.txt", "hello") }()
			e.settleRunning("pending wake", func(r *lifecycle.View) bool { return r.PendingWake })
			select {
			case err := <-done:
				t.Fatalf("the file operation ran during the pause: %v", err)
			default:
			}
			close(k.pauseGate)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(wait):
				t.Fatal("the file operation did not finish")
			}
			if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept"}) {
				t.Fatalf("events %v", got)
			}
			st := e.gw.Staged()
			if len(st) != 2 || st[1].GetData().GetAgentSandboxWoke().GetTrigger() != "file" || st[1].Cause != nil {
				t.Fatalf("staged %v", st)
			}
			got, err := e.readFile("/home/user/workspace/note.txt")
			if err != nil || got != "hello" {
				t.Fatalf("read %q, %v", got, err)
			}
			if h := e.sandbox().Holds(); !slices.Equal(h, []string{"file WriteFile", "file ReadFile"}) {
				t.Fatalf("holds %v", h)
			}
		})
	}
}

func TestSleepWaitsForAFileOperation(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		if _, err := e.rt.ListEntries(e.ctx, &svcv1.ListEntriesRequest{AgentId: e.agent, Path: "/home/user"}); err != nil {
			t.Fatal(err)
		}
		r := e.settle("awake", inState(lifecycle.Awake))
		if st := e.gw.Staged(); len(st) != 1 || st[0].GetData().GetAgentSandboxWoke().GetTrigger() != "file" {
			t.Fatalf("staged %v", st)
		}
		if h := e.sandbox().Holds(); len(h) == 0 {
			t.Fatal("the file operation sent no hold")
		}
		if _, err := e.rt.Sleep(e.ctx, &svcv1.SleepRequest{AgentId: e.agent}); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("a sleep decided while a file operation began: %v", err)
		}
		if r = e.record(); r.State != lifecycle.Awake || r.OpID != "" || !k.provider.Running(r.SandboxID) {
			t.Fatalf("the sandbox was paused under a file operation: %+v", r)
		}
		e.sleepsLater()
	})
}

func TestExecHoldsWhileItRuns(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	gate := make(chan struct{})
	e.sandboxes.ExecGate = gate
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	stream, err := e.rt.Exec(ctx, &svcv1.ExecRequest{AgentId: e.agent, Command: []string{"echo", "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Header(); err != nil {
		t.Fatal(err)
	}
	r := e.settle("awake", inState(lifecycle.Awake))
	deadline := time.Now().Add(wait)
	for !slices.Equal(e.sandboxes.Sandbox(r.SandboxID).Holds(), []string{"exec start"}) {
		if time.Now().After(deadline) {
			t.Fatalf("holds %v", e.sandboxes.Sandbox(r.SandboxID).Holds())
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := e.gw.Staged()
	if len(st) != 1 || st[0].GetData().GetAgentSandboxWoke().GetTrigger() != "exec" {
		t.Fatalf("staged %v", st)
	}
	close(gate)
	var out string
	var exit *svcv1.ExecExit
	for {
		f, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		out += f.GetStdout()
		if f.GetExit() != nil {
			exit = f.GetExit()
		}
	}
	if out != "hi\n" || exit == nil || exit.ExitCode == nil || *exit.ExitCode != 0 {
		t.Fatalf("out %q exit %v", out, exit)
	}
	if h := e.sandboxes.Sandbox(r.SandboxID).Holds(); !slices.Equal(h, []string{"exec start", "exec end"}) {
		t.Fatalf("holds %v", h)
	}
	e.sleepsLater()
}

func TestExecKilledWhenTheCallEnds(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	e.wake(ids.New("evt"))
	ctx, cancel := context.WithCancel(e.ctx)
	stream, err := e.rt.Exec(ctx, &svcv1.ExecRequest{AgentId: e.agent, Command: []string{"wait"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Header(); err != nil {
		t.Fatal(err)
	}
	cancel()
	sb := e.sandbox()
	deadline := time.Now().Add(wait)
	for !slices.Equal(sb.Holds(), []string{"exec start", "exec end"}) {
		if time.Now().After(deadline) {
			t.Fatalf("the command was not killed: holds %v", sb.Holds())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPty(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	if _, err := e.rt.ListPtys(e.ctx, &svcv1.ListPtysRequest{AgentId: e.agent}); code(err) != codes.Unavailable {
		t.Fatalf("ListPtys on a sleeping sandbox: %v", err)
	}
	if r := e.record(); r != nil {
		t.Fatalf("ListPtys woke the sandbox: %+v", r)
	}
	open := &svcv1.OpenPtyRequest{AgentId: e.agent, Id: "tab-1", Cols: 80, Rows: 24}
	p, err := e.rt.OpenPty(e.ctx, open)
	if err != nil || p.GetState() != "running" {
		t.Fatalf("open %v, %v", p, err)
	}
	if st := e.gw.Staged(); len(st) != 1 || st[0].GetData().GetAgentSandboxWoke().GetTrigger() != "pty" {
		t.Fatalf("staged %v", st)
	}
	if _, err := e.rt.OpenPty(e.ctx, open); err != nil {
		t.Fatalf("opening the same pty again: %v", err)
	}
	open.Cols = 100
	if _, err := e.rt.OpenPty(e.ctx, open); code(err) != codes.AlreadyExists {
		t.Fatalf("opening the id with another request: %v", err)
	}

	attach := func() svcv1.Runtime_AttachPtyClient {
		a, err := e.rt.AttachPty(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{AgentId: e.agent, Id: "tab-1"}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Header(); err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := attach()
	if err := a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Data{Data: []byte("ls\n")}}); err != nil {
		t.Fatal(err)
	}
	if out, err := a.Recv(); err != nil || string(out.GetData()) != "ls\n" {
		t.Fatalf("output %v, %v", out, err)
	}
	got, err := e.rt.GetPty(e.ctx, &svcv1.GetPtyRequest{AgentId: e.agent, Id: "tab-1"})
	if err != nil || got.GetAttached() != 1 {
		t.Fatalf("get %v, %v", got, err)
	}
	b := attach()
	if out, err := b.Recv(); err != nil || string(out.GetData()) != "ls\n" {
		t.Fatalf("scrollback %v, %v", out, err)
	}
	if _, err := e.rt.ClosePty(e.ctx, &svcv1.ClosePtyRequest{AgentId: e.agent, Id: "tab-1"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []svcv1.Runtime_AttachPtyClient{a, b} {
		out, err := s.Recv()
		if err != nil || out.GetExit() == nil {
			t.Fatalf("after close %v, %v", out, err)
		}
		if _, err := s.Recv(); !errors.Is(err, io.EOF) {
			t.Fatalf("the attach did not end: %v", err)
		}
	}
	if _, err := e.rt.GetPty(e.ctx, &svcv1.GetPtyRequest{AgentId: e.agent, Id: "nope"}); code(err) != codes.NotFound {
		t.Fatalf("an unknown pty: %v", err)
	}
	h := e.sandbox().Holds()
	if !slices.Contains(h, "pty attach") || !slices.Contains(h, "pty io") || !slices.Contains(h, "pty detach") {
		t.Fatalf("holds %v", h)
	}
}

func TestPtysOfASandboxThatCannotBeReached(t *testing.T) {
	k, gone := e2bKit(t), &sync.Map{}
	k.viaProvider = true
	e := newEnvWith(t, k, apiFake{deleted: gone})
	e.wake(ids.New("evt"))
	gone.Store(e.agent, true)
	if got, err := e.rt.ListPtys(e.ctx, &svcv1.ListPtysRequest{AgentId: e.agent}); code(err) != codes.NotFound {
		t.Fatalf("the ptys are %v, %v", got, err)
	}
}

func TestWatchWakesNothing(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	w, err := e.rt.Watch(ctx, &svcv1.WatchRequest{AgentId: e.agent, Path: "/home/user/workspace"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Header(); err != nil {
		t.Fatal(err)
	}
	frames := make(chan *svcv1.WatchFrame, 16)
	go func() {
		for {
			f, err := w.Recv()
			if err != nil {
				close(frames)
				return
			}
			frames <- f
		}
	}()
	next := func() *svcv1.WatchFrame {
		select {
		case f := <-frames:
			return f
		case <-time.After(wait):
			t.Fatal("no frame")
		}
		return nil
	}
	if r := e.record(); r != nil {
		t.Fatalf("the watch woke the sandbox: %+v", r)
	}
	r := e.wake(ids.New("evt"))
	if f := next(); f.GetResync() == nil {
		t.Fatalf("first frame %v", f)
	}
	sb := e.sandboxes.Sandbox(r.SandboxID)
	sb.Change("/home/user/workspace/a.txt", "created")
	if f := next(); f.GetChange().GetPath() != "/home/user/workspace/a.txt" {
		t.Fatalf("frame %v", f)
	}
	e.sandboxes.Down(r.SandboxID)
	if f := next(); f.GetResync() == nil {
		t.Fatalf("after a gap %v", f)
	}
	if len(sb.Holds()) != 0 {
		t.Fatalf("the watch held the sandbox: %v", sb.Holds())
	}
}

func TestLostSandboxRefusesAccess(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	r := e.wake(ids.New("evt"))
	e.sleep()
	e.lose(r)
	if _, err := e.rt.OpenPty(e.ctx, &svcv1.OpenPtyRequest{AgentId: e.agent, Id: "t"}); code(err) != codes.FailedPrecondition {
		t.Fatalf("OpenPty: %v", err)
	}
	s, err := e.rt.Exec(e.ctx, &svcv1.ExecRequest{AgentId: e.agent, Command: []string{"echo"}})
	if err == nil {
		_, err = s.Recv()
	}
	if code(err) != codes.FailedPrecondition {
		t.Fatalf("Exec: %v", err)
	}
	w, err := e.rt.Watch(e.ctx, &svcv1.WatchRequest{AgentId: e.agent})
	if err == nil {
		_, err = w.Recv()
	}
	if code(err) != codes.FailedPrecondition {
		t.Fatalf("Watch: %v", err)
	}
}

func TestWatchEndsWithTheSandboxServiceError(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	e.wake(ids.New("evt"))
	w, err := e.rt.Watch(e.ctx, &svcv1.WatchRequest{AgentId: e.agent, Path: "relative"})
	if err == nil {
		_, err = w.Recv()
	}
	if code(err) != codes.InvalidArgument {
		t.Fatalf("a watch of a path the sandbox service refuses: %v", err)
	}
}

func TestWatchEndsWithTheCall(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	r := e.wake(ids.New("evt"))
	ctx, cancel := context.WithCancel(e.ctx)
	w, err := e.rt.Watch(ctx, &svcv1.WatchRequest{AgentId: e.agent, Path: "/home/user"})
	if err != nil {
		t.Fatal(err)
	}
	if f, err := w.Recv(); err != nil || f.GetResync() == nil {
		t.Fatalf("first frame %v, %v", f, err)
	}
	cancel()
	ended := make(chan error, 1)
	go func() {
		_, err := w.Recv()
		ended <- err
	}()
	select {
	case err := <-ended:
		if code(err) != codes.Canceled {
			t.Fatalf("the cancelled watch ended with %v", err)
		}
	case <-time.After(wait):
		t.Fatal("the cancelled watch did not end")
	}
	sb := e.sandboxes.Sandbox(r.SandboxID)
	e.await("the sandbox service's watch stayed open", func() bool { return sb.Watches() == 0 })
}

func TestAttachEndsWhenTheClientGoes(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	if _, err := e.rt.OpenPty(e.ctx, &svcv1.OpenPtyRequest{AgentId: e.agent, Id: "tab-1", Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	a, err := e.rt.AttachPty(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(&svcv1.PtyInput{Input: &svcv1.PtyInput_Attach{Attach: &svcv1.PtyAttach{AgentId: e.agent, Id: "tab-1"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Header(); err != nil {
		t.Fatal(err)
	}
	cancel()
	sb := e.sandbox()
	e.await("the attach did not end", func() bool { return slices.Contains(sb.Holds(), "pty detach") })
	p, err := e.rt.GetPty(e.ctx, &svcv1.GetPtyRequest{AgentId: e.agent, Id: "tab-1"})
	if err != nil || p.GetAttached() != 0 {
		t.Fatalf("pty %v, %v", p, err)
	}
	e.sleepsLater()
}

func TestWriteCancelledMidTransfer(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	ctx, cancel := context.WithCancel(e.ctx)
	w, err := e.rt.WriteFile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Header{Header: &svcv1.WriteFileHeader{AgentId: e.agent, Path: "/home/user/half.txt"}}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Send(&svcv1.WriteFileRequest{Part: &svcv1.WriteFileRequest_Data{Data: []byte("first chunk")}}); err != nil {
		t.Fatal(err)
	}
	r := e.settle("awake", inState(lifecycle.Awake))
	sb := e.sandboxes.Sandbox(r.SandboxID)
	e.await("the write did not reach the sandbox service", func() bool { return slices.Contains(sb.Holds(), "file WriteFile") })
	cancel()
	e.await("the sandbox service did not see the write end", func() bool { return slices.Equal(sb.Aborted(), []string{"WriteFile"}) })
	if _, ok := sb.File("/home/user/half.txt"); ok {
		t.Fatal("a cancelled write committed a partial file")
	}
	e.sleepsLater()
}

func TestSandboxServiceThroughTheProvider(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		k.viaProvider = true
		k.keys = testKeys(t)
		e := newEnv(t, k)
		r := e.wake(ids.New("evt"))
		e.sandboxes.Serve(r.SandboxID, k.listen(t, r.SandboxID))
		stream, err := e.rt.Exec(e.ctx, &svcv1.ExecRequest{AgentId: e.agent, Command: []string{"echo", "via", "the", "provider"}})
		if err != nil {
			t.Fatal(err)
		}
		var out string
		for {
			f, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			out += f.GetStdout()
		}
		if out != "via the provider\n" {
			t.Fatalf("out %q", out)
		}
		if h := e.sandbox().Holds(); !slices.Equal(h, []string{"exec start", "exec end"}) {
			t.Fatalf("holds %v", h)
		}
	})
}

type noSecrets struct{}

func (noSecrets) Report(int, int, bool) (holdreport.Answer, error) {
	return holdreport.Answer{Env: map[string]string{}}, nil
}

func TestTheSandboxServiceTakesTheRuntimesCredential(t *testing.T) {
	k := localKit(t)
	k.viaProvider = true
	k.keys = testKeys(t)
	e := newEnv(t, k)
	r := e.wake(ids.New("evt"))
	written, err := k.readRoot(r.SandboxID, sandboxlayout.RuntimeKeys)
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != k.keys.PublicKeys() {
		t.Fatalf("the sandbox holds the keys %q", written)
	}
	keysFile := filepath.Join(t.TempDir(), "runtime-keys")
	if err := os.WriteFile(keysFile, written, 0o644); err != nil {
		t.Fatal(err)
	}
	lis := k.listen(t, r.SandboxID)
	svc, err := sandboxsvc.New(sandboxsvc.Config{Workspace: t.TempDir(), Holds: noSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	served := make(chan error, 1)
	check := sandboxsvc.CredentialCheck(keysFile, e.agent, e.clock.Now)
	presented := make(chan string, 8)
	go func() {
		served <- svc.Serve(ctx, lis, func(credential string) error {
			select {
			case presented <- credential:
			default:
			}
			return check(credential)
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-served
	})
	stream, err := e.rt.Exec(e.ctx, &svcv1.ExecRequest{AgentId: e.agent, Command: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	for {
		f, err := stream.Recv()
		if err != nil {
			t.Fatalf("exec with the sandbox credential: %v", err)
		}
		if f.GetExit() != nil {
			break
		}
	}
	c, err := k.keys.Verify(<-presented, signedtoken.AudienceSandbox, e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if c.Subject != e.agent || c.Project != "prj_1" {
		t.Fatalf("the sandbox credential names %s in %s", c.Subject, c.Project)
	}
}
