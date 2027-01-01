// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package ssh

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

func machineConfig(t *testing.T) (Config, []byte) {
	t.Helper()
	host, user, keyFile, hostKey, paddockd := os.Getenv("PADDOCK_E2E_SSH_HOST"), os.Getenv("PADDOCK_E2E_SSH_USER"),
		os.Getenv("PADDOCK_E2E_SSH_KEY"), os.Getenv("PADDOCK_E2E_SSH_HOST_KEY"), os.Getenv("PADDOCK_E2E_SSH_PADDOCKD")
	if host == "" || user == "" || keyFile == "" || hostKey == "" || paddockd == "" {
		t.Skip("PADDOCK_E2E_SSH_HOST, _USER, _KEY, _HOST_KEY and _PADDOCKD are not set; run scripts/e2e-ssh.sh")
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(paddockd)
	if err != nil {
		t.Fatal(err)
	}
	c := Config{Host: host, User: user, PrivateKey: string(key), HostKey: hostKey}
	if p := os.Getenv("PADDOCK_E2E_SSH_PORT"); p != "" {
		if c.Port, err = strconv.Atoi(p); err != nil {
			t.Fatal(err)
		}
	}
	return c, bin
}

func machineProvider(t *testing.T, c Config, bin []byte) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/paddockd") {
			http.NotFound(w, r)
			return
		}
		w.Write(bin)
	}))
	t.Cleanup(srv.Close)
	p, err := New(c, daemonrelease.New(srv.URL, http.DefaultClient), (&net.Dialer{}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func machineRun(t *testing.T, p *Provider, script string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := p.root(ctx, script, nil)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("on the machine: %s\n= %+v, %v", script, res, err)
	}
	return strings.TrimSpace(res.Stdout)
}

func clearMachine(t *testing.T, p *Provider) {
	t.Helper()
	ctx := context.Background()
	found, err := p.List(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range found {
		if err := p.Kill(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
}

type service struct {
	keys  *signedtoken.Keys
	agent string
}

func wake(t *testing.T, p *Provider, id string) service {
	t.Helper()
	ctx := context.Background()
	resumed, err := p.Resume(ctx, id)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	seed, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := signedtoken.ParseKeys(seed)
	if err != nil {
		t.Fatal(err)
	}
	agent := machineRun(t, p, `sed -n 's/.*"paddock_agent_id":"\([^"]*\)".*/\1/p' `+RecordPath)
	if err := cmp.Or(p.Check(ctx, id), sandboxtest.Write(ctx, p, id, sandbox.Files{Keys: keys.PublicKeys(),
		Env: append([]string{"PADDOCK_AGENT_ID=" + agent}, resumed.Env...)})); err != nil {
		t.Fatalf("get the machine ready for paddockd: %v", err)
	}
	machineRun(t, p, daemonrelease.SuperviseScript(sandbox.ScriptRoot+sandboxlayout.BinDir+"/current/paddockd", 0, "", true))
	waitMachine(t, p, id, sandbox.StateRunning)
	return service{keys: &keys, agent: agent}
}

func waitMachine(t *testing.T, p *Provider, id string, want sandbox.State) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		sb, err := p.KeepAlive(context.Background(), id)
		if err == nil && sb.State == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("KeepAlive = %+v, %v; want %s", sb, err, want)
		}
	}
}

func reach(t *testing.T, p *Provider, id string, s service) {
	t.Helper()
	ctx := context.Background()
	cred, err := s.keys.Issue(signedtoken.AudienceSandbox, s.agent, "", time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient("passthrough:///"+id,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return p.Connect(ctx, id) }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rt := svcv1.NewRuntimeClient(conn)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		cctx, cancel := context.WithTimeout(signedtoken.WithBearer(ctx, cred), 10*time.Second)
		_, err := rt.ListEntries(cctx, &svcv1.ListEntriesRequest{Path: "/"})
		cancel()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("ListEntries through Connect: %v; the supervisor's log: %s", err,
				machineRun(t, p, `tail -n 50 /var/lib/paddock/log/supervisor.log /var/lib/paddock/log/supervisor.out || true`))
		}
	}
}

func TestMachineContract(t *testing.T) {
	c, bin := machineConfig(t)
	sandboxtest.Run(t, func(t *testing.T) sandboxtest.Setup {
		p := machineProvider(t, c, bin)
		clearMachine(t, p)
		off := c
		off.Host, off.Port = "127.0.0.1", 1
		return sandboxtest.Setup{Provider: p, Image: Image, Unreachable: machineProvider(t, off, bin),
			Inspect: sandboxtest.InspectRoot(p), RootOwner: "root", OneSandbox: true,
			Supervise: func(t *testing.T, id string) { wake(t, p, id) }}
	})
}

func TestMachineSandbox(t *testing.T) {
	c, bin := machineConfig(t)
	p := machineProvider(t, c, bin)
	ctx := context.Background()
	clearMachine(t, p)
	t.Cleanup(func() {
		clearMachine(t, p)
		machineRun(t, p, `pkill -u `+c.User+` -x sleep; rm -f /home/user/e2e-kept`)
	})

	md := map[string]string{"paddock_agent_id": "agt_e2essh", "paddock_env": "e2e"}
	id, err := p.Create(ctx, sandbox.CreateRequest{Image: Image, Key: "e2e-ssh-1", Metadata: md})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if again, err := p.Create(ctx, sandbox.CreateRequest{Image: Image, Key: "e2e-ssh-1", Metadata: md}); err != nil || again != id {
		t.Fatalf("a create retried with its key = %q, %v; want %s", again, err, id)
	}
	if other, err := p.Create(ctx, sandbox.CreateRequest{Image: Image, Key: "e2e-ssh-other", Metadata: md}); sandboxtest.Sort(err) != sandboxtest.Refused {
		t.Fatalf("a second create = %q, %v; want: %s", other, err, sandboxtest.Refused)
	}
	if _, err := p.KeepAlive(ctx, "ssh-"+strings.Repeat("0", 32)); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive of a sandbox the machine does not record = %v; want not found", err)
	}

	svc := wake(t, p, id)
	reach(t, p, id, svc)
	listen := machineRun(t, p, `ss -Hltn 'sport = :7780' | awk '{print $4}'`)
	if listen != SandboxAddr {
		t.Fatalf("the sandbox service listens on %q; want only %s", listen, SandboxAddr)
	}
	ip := machineRun(t, p, `hostname -I | cut -d' ' -f1`)
	if out := machineRun(t, p, `timeout 5 bash -c 'exec 3<>/dev/tcp/`+ip+`/7780' 2>/dev/null && echo open || echo closed`); out != "closed" {
		t.Fatalf("the sandbox service at %s:7780 on the machine is %s", ip, out)
	}
	if nc, err := net.DialTimeout("tcp", net.JoinHostPort(c.Host, "7780"), 5*time.Second); err == nil {
		nc.Close()
		t.Fatalf("the sandbox service is reachable at %s:7780 from outside the machine", c.Host)
	}

	login := `pgrep -u ` + c.User + ` -x sleep >/dev/null && echo login; pgrep -x sshd >/dev/null && echo sshd; pgrep -u user >/dev/null && echo user; true`
	machineRun(t, p, `setsid runuser -u `+c.User+` -- sleep 10001 </dev/null >/dev/null 2>&1 &
setsid runuser -u user -- sleep 10002 </dev/null >/dev/null 2>&1 &
sleep 1`)
	if got := machineRun(t, p, login); got != "login\nsshd\nuser" {
		t.Fatalf("before the sleep the machine runs %q", got)
	}

	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	waitMachine(t, p, id, sandbox.StatePaused)
	if got := machineRun(t, p, login); got != "login\nsshd" {
		t.Fatalf("asleep the machine runs %q; want the login account's process and sshd only", got)
	}
	reach(t, p, id, wake(t, p, id))

	machineRun(t, p, `setsid runuser -u user -- sleep 10002 </dev/null >/dev/null 2>&1 & sleep 1`)
	if err := p.Reboot(ctx, id); err != nil {
		t.Fatalf("Reboot: %v", err)
	}
	waitMachine(t, p, id, sandbox.StatePaused)
	if got := machineRun(t, p, login); got != "login\nsshd" {
		t.Fatalf("after the reboot the machine runs %q; want the login account's process and sshd only", got)
	}
	reach(t, p, id, wake(t, p, id))

	machineRun(t, p, `runuser -u user -- sh -c 'echo kept >/home/user/e2e-kept' && touch /var/lib/paddock/e2e-state`)
	if err := p.Kill(ctx, id); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if _, err := p.KeepAlive(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive of the killed sandbox = %v; want not found", err)
	}
	if err := p.Kill(ctx, id); err != nil {
		t.Fatalf("Kill again: %v", err)
	}
	if got := machineRun(t, p, `[ -e `+RecordPath+` ] && echo record; cat /home/user/e2e-kept; `+login); got != "kept\nlogin\nsshd" {
		t.Fatalf("after the kill the machine has %q; want /home/user kept, the login account's process and sshd", got)
	}

	md["paddock_agent_id"] = "agt_e2essh2"
	again, err := p.Create(ctx, sandbox.CreateRequest{Image: Image, Key: "e2e-ssh-2", Metadata: md})
	if err != nil || again == id {
		t.Fatalf("the recreate = %q, %v; want a new sandbox", again, err)
	}
	if got := machineRun(t, p, `cat /home/user/e2e-kept; [ -e /var/lib/paddock/e2e-state ] && echo state; true`); got != "kept" {
		t.Fatalf("after the recreate the machine has %q; want /home/user kept and paddock's state cleared", got)
	}
	reach(t, p, again, wake(t, p, again))
}
