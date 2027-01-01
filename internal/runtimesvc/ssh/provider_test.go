// SPDX-License-Identifier: AGPL-3.0-only

package ssh

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh/sshtest"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const holdScript = `l="` + sandbox.ScriptRoot + sandboxlayout.SupervisorLock + `"
mkdir -p "${l%/*}"
if [ -e "$l" ] && ! flock -n -s "$l" true; then exit 0; fi
setsid bash -c 'exec 9>>"$1"; flock -x 9; exec -a "$2" sleep 100000' hold "$l" "` + sandbox.ScriptRoot + sandboxlayout.BinDir + `/current/paddockd" </dev/null >/dev/null 2>&1 &
while flock -n -s "$l" true; do sleep 0.01; done`

func testMachine(t *testing.T) (*testServer, string) {
	t.Helper()
	s := startServer(t)
	root := t.TempDir()
	s.SetEnv("PADDOCK_ROOT=" + root)
	s.Replace(stopUserScript, "true")
	dir := filepath.Join(root, sandboxlayout.BinDir, releasefake.Version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "paddockd"), releasefake.Binary, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(releasefake.Version, filepath.Join(root, sandboxlayout.BinDir, "current")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Shell("/bin/bash -c "+sandbox.Quote(daemonrelease.StopScript), nil, nil, nil) })
	return s, root
}

func testProvider(t *testing.T, c Config) *Provider {
	t.Helper()
	p, err := New(c, releasefake.Releases(), (&net.Dialer{}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func hold(t *testing.T, p *Provider, id string) {
	t.Helper()
	if res, err := p.RunRoot(context.Background(), id, holdScript); err != nil || res.ExitCode != 0 {
		t.Fatalf("start the supervisor = %+v, %v", res, err)
	}
}

func unreachable(t *testing.T, c Config) Config {
	t.Helper()
	c.Port = porttest.Port(t)
	return c
}

func TestConformance(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	sandboxtest.Run(t, func(t *testing.T) sandboxtest.Setup {
		s, _ := testMachine(t)
		p := testProvider(t, s.config("root"))
		t.Cleanup(func() {
			if ran := s.Ran(); len(ran) == 0 || sandboxtest.NamesASecret(ran...) {
				t.Errorf("a secret or a credential is in a command: %q", ran)
			}
		})
		return sandboxtest.Setup{Provider: p, Unreachable: testProvider(t, unreachable(t, s.config("root"))),
			Inspect: sandboxtest.InspectRoot(p), RootOwner: me.Username, OneSandbox: true,
			Listen: func(t *testing.T, id string) net.Listener {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				s.SetForward(func(addr string) string {
					if addr == SandboxAddr {
						return ln.Addr().String()
					}
					return addr
				})
				return ln
			},
			Supervise: func(t *testing.T, id string) { hold(t, p, id) }}
	})
}

func TestCreate(t *testing.T) {
	ctx := context.Background()
	s, root := testMachine(t)
	p := testProvider(t, s.config("root"))
	md := map[string]string{"paddock_agent_id": "agt_1", "paddock_env": "test"}
	id, err := p.Create(ctx, sandbox.CreateRequest{Key: "key-1", Metadata: md})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := p.Create(ctx, sandbox.CreateRequest{Key: "key-1", Metadata: md}); err != nil || again != id {
		t.Fatalf("a create retried with its key = %q, %v; want %q", again, err, id)
	}
	if other, err := p.Create(ctx, sandbox.CreateRequest{Key: "key-2", Metadata: md}); !strings.Contains(sandbox.Reason(err), id) {
		t.Fatalf("a second create while %s is recorded = %q, %v; want it refused, and the reason to name the sandbox", id, other, err)
	}
	if _, err := p.Create(ctx, sandbox.CreateRequest{Key: "key-2", Metadata: md}); !strings.Contains(sandbox.Reason(err), id) {
		t.Fatalf("the second create retried = %v; want it refused", err)
	}
	b, err := os.ReadFile(filepath.Join(root, RecordPath))
	if err != nil || !strings.Contains(string(b), `"id":"`+id+`"`) || !strings.Contains(string(b), `"paddock_agent_id":"agt_1"`) {
		t.Fatalf("%s = %q, %v", RecordPath, b, err)
	}
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StatePaused || sb.Reported != "paused" || !sb.RunEnd.IsZero() {
		t.Fatalf("KeepAlive with no supervisor = %+v, %v; want paused", sb, err)
	}
	hold(t, p, id)
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StateRunning {
		t.Fatalf("KeepAlive while the supervisor runs = %+v, %v; want running", sb, err)
	}
}

func TestKillAndCreateClearPaddocksState(t *testing.T) {
	ctx := context.Background()
	s, root := testMachine(t)
	p := testProvider(t, s.config("root"))
	id, err := p.Create(ctx, sandbox.CreateRequest{Key: "first"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"/var/lib/paddock/state/agent.db", "/etc/paddock/daemon.env", "/etc/paddock/runtime-keys",
		sandbox.SecretsPath, sandboxlayout.CredentialsDir + "gateway", "/home/user/workspace/kept", "/etc/paddock/operator"} {
		file := filepath.Join(root, f)
		if err := cmp.Or(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, []byte("x"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.Upload(ctx, id, []byte("never run")); err != nil {
		t.Fatal(err)
	}
	hold(t, p, id)
	if err := p.Kill(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, RecordPath)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s after Kill: %v", RecordPath, err)
	}
	for f, kept := range map[string]bool{"/var/lib/paddock/state/agent.db": true, "/etc/paddock/daemon.env": false,
		"/etc/paddock/runtime-keys": false, sandbox.SecretsPath: false, "/etc/paddock/credentials": false,
		"/home/user/workspace/kept": true, "/etc/paddock/operator": true} {
		if _, err := os.Stat(filepath.Join(root, f)); (err == nil) != kept {
			t.Errorf("%s after Kill: %v, want kept %v", f, err, kept)
		}
	}
	next, err := p.Create(ctx, sandbox.CreateRequest{Key: "second"})
	if err != nil || next == id {
		t.Fatalf("a create after Kill = %q, %v", next, err)
	}
	for f, kept := range map[string]bool{"/var/lib/paddock/state": false, "/etc/paddock/daemon.env": false, "/etc/paddock/runtime-keys": false,
		sandbox.SecretsPath: false, "/etc/paddock/credentials": false, "/home/user/workspace/kept": true, "/etc/paddock/operator": true,
		"/var/lib/paddock/log": true, "/var/lib/paddock/run": true} {
		if _, err := os.Stat(filepath.Join(root, f)); (err == nil) != kept {
			t.Errorf("%s after a create: %v, want kept %v", f, err, kept)
		}
	}
}

func TestNoRecordIsNotFound(t *testing.T) {
	ctx := context.Background()
	s, root := testMachine(t)
	p := testProvider(t, s.config("root"))
	id, err := p.Create(ctx, sandbox.CreateRequest{Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, RecordPath)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.KeepAlive(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive with no record = %v, want not found", err)
	}
	if _, err := p.Resume(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Resume with no record = %v, want not found", err)
	}
	if err := p.Pause(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Pause with no record = %v, want not found", err)
	}
	if _, err := p.RunRoot(ctx, id, "true"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("RunRoot with no record = %v, want not found", err)
	}
	if err := p.Check(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Check with no record = %v, want not found", err)
	}
	if _, err := p.Upload(ctx, id, []byte("x")); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Upload with no record = %v, want not found", err)
	}
	if _, err := os.Stat(filepath.Join(root, sandboxlayout.CredentialsDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Upload with no record wrote: %v", err)
	}
	if _, err := p.Connect(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Connect with no record = %v, want not found", err)
	}
	if found, err := p.List(ctx, nil); err != nil || len(found) != 0 {
		t.Fatalf("List with no record = %+v, %v", found, err)
	}
	other, err := p.Create(ctx, sandbox.CreateRequest{Key: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.KeepAlive(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive with another sandbox recorded = %v, want not found", err)
	}
	if err := p.Kill(ctx, id); err != nil {
		t.Fatalf("Kill of a sandbox not recorded = %v", err)
	}
	if _, err := p.KeepAlive(ctx, other); err != nil {
		t.Fatalf("the recorded sandbox after a Kill of another = %v", err)
	}
	if _, err := p.KeepAlive(ctx, "nope"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive of a malformed id = %v, want not found", err)
	}
	if _, err := p.RunRoot(ctx, "", "true"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("RunRoot of no id = %v, want not found", err)
	}
	if _, err := p.RunRoot(ctx, id, `exit 3`); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("RunRoot of another sandbox = %v, want not found", err)
	}
	if res, err := p.RunRoot(ctx, other, `exit 3`); err != nil || res.ExitCode != 3 {
		t.Fatalf("a script of the recorded sandbox that exits 3 = %+v, %v", res, err)
	}
}

func TestAFailedStopStopsTheScript(t *testing.T) {
	ctx := context.Background()
	s, root := testMachine(t)
	s.Replace(daemonrelease.StopScript, "false")
	p := testProvider(t, s.config("root"))
	const id = "ssh-0123456789abcdef0123456789abcdef"
	f := filepath.Join(root, RecordPath)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(`{"id":"`+id+`","metadata":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.Kill(ctx, id); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("Kill when the stop fails = %v, want an error", err)
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatalf("Kill removed the record though the stop failed: %v", err)
	}
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(ctx, sandbox.CreateRequest{Key: "k"}); err == nil {
		t.Fatal("Create when the stop fails succeeded")
	}
	if _, err := os.Stat(f); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Create recorded a sandbox though the stop failed: %v", err)
	}
}

func TestAnUnreachableMachineIsNotALostSandbox(t *testing.T) {
	ctx := t.Context()
	s, _ := testMachine(t)
	p := testProvider(t, unreachable(t, s.config("root")))
	const id = "ssh-00000000000000000000000000000000"
	_, keep := p.KeepAlive(ctx, id)
	_, create := p.Create(ctx, sandbox.CreateRequest{Key: "k"})
	_, run := p.RunRoot(ctx, id, "true")
	_, connect := p.Connect(ctx, id)
	_, upload := p.Upload(ctx, id, nil)
	for name, err := range map[string]error{"keepalive": keep, "create": create, "kill": p.Kill(ctx, id), "run": run,
		"check": p.Check(ctx, id), "upload": upload, "connect": connect, "probe": p.Probe(ctx)} {
		if sandboxtest.Sort(err) != sandboxtest.Again {
			t.Errorf("%s on an unreachable machine = %v, want: %s", name, err, sandboxtest.Again)
		}
	}
}

func TestTheAddressAndThePort(t *testing.T) {
	cfg := startServer(t).config("paddock")
	cfg.Port = 0
	if p := testProvider(t, cfg); p.addr != "127.0.0.1:22" {
		t.Fatalf("without a port = %s", p.addr)
	}
	cfg.Host, cfg.Port = "2001:db8::1", 2222
	if p := testProvider(t, cfg); p.addr != "[2001:db8::1]:2222" {
		t.Fatalf("an IPv6 address = %s", p.addr)
	}
}

func TestProbeFindsPaddockd(t *testing.T) {
	s, root := testMachine(t)
	p := testProvider(t, s.config("root"))
	if err := p.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, sandboxlayout.BinDir)); err != nil {
		t.Fatal(err)
	}
	r, ok := errors.AsType[*sandbox.Refused](p.Probe(t.Context()))
	if !ok || r.Field != "host" || !strings.Contains(r.Reason, "deploy/ssh/setup-machine.sh") {
		t.Fatalf("a probe of a machine without paddockd = %+v", r)
	}
}

func TestResume(t *testing.T) {
	ctx := context.Background()
	s, _ := testMachine(t)
	p := testProvider(t, s.config("root"))
	id, err := p.Create(ctx, sandbox.CreateRequest{Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.Resume(ctx, id)
	if err != nil || !slices.Equal(r.Env, []string{"PADDOCK_SANDBOX_ADDR=127.0.0.1:7780"}) {
		t.Fatalf("Resume = %+v, %v", r, err)
	}
}

func TestStopsPaddockAndTheSandboxUserOnly(t *testing.T) {
	ctx := context.Background()
	s, root := testMachine(t)
	p := testProvider(t, s.config("root"))
	id, err := p.Create(ctx, sandbox.CreateRequest{Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := p.RunRoot(ctx, id, `setsid sleep 100001 </dev/null >/dev/null 2>&1 & echo $!`); err != nil || res.ExitCode != 0 {
		t.Fatalf("start another process = %+v, %v", res, err)
	}
	t.Cleanup(func() { s.Shell("pkill -KILL -f '^sleep 100001$'", nil, nil, nil) })
	for _, op := range []struct {
		name string
		do   func() error
	}{
		{"pause", func() error { return p.Pause(ctx, id) }},
		{"reboot", func() error { return p.Reboot(ctx, id) }},
		{"kill", func() error { return p.Kill(ctx, id) }},
	} {
		hold(t, p, id)
		before := len(s.Ran())
		if err := op.do(); err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		if _, err := os.Stat(root); err != nil {
			t.Fatal(err)
		}
		if res, _ := p.root(ctx, stateScript, nil); res.Stdout != "paused\n" {
			t.Fatalf("the supervisor after %s: %q", op.name, res.Stdout)
		}
		if res, _ := p.root(ctx, `pgrep -f '^sleep 100001$' >/dev/null && echo alive`, nil); res.Stdout != "alive\n" {
			t.Fatalf("%s stopped a process that is neither paddock's nor the sandbox user's", op.name)
		}
		stopped := false
		for _, cmd := range s.Ran()[before:] {
			script, _, _ := sshtest.RootScript(cmd)
			stopped = stopped || strings.Contains(script, stopUserScript)
		}
		if !stopped {
			t.Fatalf("%s did not stop the sandbox user's processes", op.name)
		}
	}
}

func TestConnectReachesTheLoopbackService(t *testing.T) {
	s, _ := testMachine(t)
	var asked []string
	s.SetForward(func(addr string) string {
		asked = append(asked, addr)
		return "127.0.0.1:1"
	})
	p := testProvider(t, s.config("root"))
	id, err := p.Create(context.Background(), sandbox.CreateRequest{Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Connect(context.Background(), id); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("Connect with nothing listening = %v, want: %s", err, sandboxtest.Again)
	}
	if len(asked) == 0 || asked[0] != "127.0.0.1:7780" {
		t.Fatalf("Connect forwarded to %v, want 127.0.0.1:7780", asked)
	}
}

func TestResumeRejectsAnUnpublishedPaddockd(t *testing.T) {
	s, root := testMachine(t)
	p := testProvider(t, s.config("root"))
	id, err := p.Create(t.Context(), sandbox.CreateRequest{Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	releasefake.CheckMissingRelease(t, p, id, root, "0.2.4")
}
