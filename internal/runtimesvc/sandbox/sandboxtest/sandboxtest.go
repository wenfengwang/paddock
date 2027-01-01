// SPDX-License-Identifier: AGPL-3.0-only

package sandboxtest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"slices"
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
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

type Setup struct {
	Provider    sandbox.Provider
	Image       string
	Unreachable sandbox.Provider
	Inspect     func(ctx context.Context, id, path string) (File, error)
	RootOwner   string
	Listen      func(t *testing.T, id string) net.Listener
	Supervise   func(t *testing.T, id string)
	OneSandbox  bool
	ListLags    time.Duration // how long List may still say what was before a Create or a Kill
}

type File struct {
	Data  string
	Mode  fs.FileMode
	Owner string
}

func InspectRoot(p sandbox.Provider) func(ctx context.Context, id, path string) (File, error) {
	return func(ctx context.Context, id, path string) (File, error) {
		f := `"` + sandbox.ScriptRoot + path + `"`
		res, err := p.RunRoot(ctx, id, `[ -e `+f+` ] || exit 3; stat -c '%U %a' -- `+f+` && cat -- `+f)
		switch {
		case err != nil:
			return File{}, err
		case res.ExitCode == 3:
			return File{}, fmt.Errorf("%s: %w", path, fs.ErrNotExist)
		case res.ExitCode != 0:
			return File{}, fmt.Errorf("inspect %s: exit %d: %s", path, res.ExitCode, res.Stderr)
		}
		head, data, _ := strings.Cut(res.Stdout, "\n")
		owner, mode, _ := strings.Cut(head, " ")
		m, err := strconv.ParseUint(mode, 8, 32)
		if err != nil {
			return File{}, fmt.Errorf("inspect %s: %q", path, head)
		}
		return File{Data: data, Mode: fs.FileMode(m), Owner: owner}, nil
	}
}

// Exec runs a command of root in a fake sandbox whose files are under root. An uploaded script runs for real. The rest goes
// to answer, and runs for real when that does not answer and it names files of the sandbox.
func Exec(root string, argv []string, answer func(argv []string) (sandbox.RunResult, bool)) (sandbox.RunResult, error) {
	if NamesASecret(argv...) {
		return sandbox.RunResult{}, errors.New("fake run: a secret or a credential is in the command")
	}
	last := len(argv) - 1
	if upload, then, ok := strings.Cut(argv[last], " || exit\n"); ok && strings.HasPrefix(upload, `sh "`+sandbox.ScriptRoot) {
		argv = append(slices.Clone(argv[:last]), upload)
		if res, err := execute(root, argv); err != nil || res.ExitCode != 0 || then == "" {
			return res, err
		}
		argv[last] = then
	}
	res, ok := answer(argv)
	if ok || !strings.Contains(argv[last], sandbox.ScriptRoot) {
		return res, nil
	}
	return execute(root, argv)
}

// NamesASecret says whether there is a value in a command that other processes of the sandbox must not see. Every secret of
// the tests begins with dummy-.
func NamesASecret(command ...string) bool {
	return slices.ContainsFunc(command, func(s string) bool { return strings.Contains(s, "dummy-") || strings.Contains(s, signedtoken.Prefix) })
}

func execute(root string, argv []string) (sandbox.RunResult, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, cmd.Dir = append(os.Environ(), "PADDOCK_ROOT="+root), root
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if _, exited := errors.AsType[*exec.ExitError](err); err != nil && !exited {
		return sandbox.RunResult{}, fmt.Errorf("fake run: %w", err)
	}
	return sandbox.RunResult{ExitCode: cmd.ProcessState.ExitCode(), Stdout: stdout.String(), Stderr: stderr.String()}, nil
}

// Write puts the daemon's files into a sandbox as the runtime does.
func Write(ctx context.Context, p sandbox.Provider, id string, f sandbox.Files) error {
	upload, err := f.Upload(ctx, p, id)
	if err != nil {
		return err
	}
	res, err := p.RunRoot(ctx, id, sandbox.Run(upload, ""))
	return cmp.Or(err, res.Failed())
}

// place writes a file as root.
func place(t *testing.T, p sandbox.Provider, id, path, data string) {
	t.Helper()
	file := `"` + sandbox.ScriptRoot + path + `"`
	res, err := p.RunRoot(t.Context(), id, `mkdir -p "$(dirname `+file+`)" && printf %s `+sandbox.Quote(data)+` >`+file)
	if err = cmp.Or(err, res.Failed()); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func Run(t *testing.T, setup func(t *testing.T) Setup) {
	t.Run("CreateWithKey", func(t *testing.T) { testCreateWithKey(t, setup(t)) })
	t.Run("Errors", func(t *testing.T) { testErrors(t, setup(t)) })
	t.Run("PauseResumeReboot", func(t *testing.T) { testPauseResumeReboot(t, setup(t)) })
	t.Run("RunRoot", func(t *testing.T) { testRunRoot(t, setup(t)) })
	t.Run("Files", func(t *testing.T) { testFiles(t, setup(t)) })
	t.Run("Connect", func(t *testing.T) { testConnect(t, setup(t)) })
	t.Run("Secrets", func(t *testing.T) { testSecrets(t, setup(t)) })
	t.Run("Kill", func(t *testing.T) { testKill(t, setup(t)) })
}

// env is of this run alone: a real service keeps the sandboxes that other runs left.
var env = fmt.Sprintf("test-%d", time.Now().UnixNano())

func newKey() string { return fmt.Sprintf("conformance-%d", time.Now().UnixNano()) }

func create(t *testing.T, s Setup, agent, key string) string {
	t.Helper()
	ctx := context.Background()
	id, err := s.Provider.Create(ctx, sandbox.CreateRequest{Image: s.Image, Key: key,
		Metadata: map[string]string{"paddock_agent_id": agent, "paddock_env": env}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { s.Provider.Kill(context.WithoutCancel(ctx), id) })
	if _, err := s.Provider.Resume(ctx, id); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if s.Supervise != nil {
		s.Supervise(t, id)
	}
	return id
}

func lists(t *testing.T, s Setup, by map[string]string, want ...string) {
	t.Helper()
	slices.Sort(want)
	for until := time.Now().Add(s.ListLags); ; time.Sleep(50 * time.Millisecond) {
		found, err := s.Provider.List(t.Context(), by)
		if err != nil {
			t.Fatalf("List by %v: %v", by, err)
		}
		if slices.Sort(found); slices.Equal(found, want) {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("List by %v = %v, want %v", by, found, want)
		}
	}
}

func testCreateWithKey(t *testing.T, s Setup) {
	ctx := context.Background()
	key := newKey()
	id := create(t, s, "agt_contract1", key)
	again, err := s.Provider.Create(ctx, sandbox.CreateRequest{Image: s.Image, Key: key,
		Metadata: map[string]string{"paddock_agent_id": "agt_contract1", "paddock_env": env}})
	if err != nil || again != id {
		t.Fatalf("a create retried with its key = %q, %v; want %q", again, err, id)
	}
	others := []string{}
	if s.OneSandbox {
		if other, err := s.Provider.Create(ctx, sandbox.CreateRequest{Image: s.Image, Key: key + "-other",
			Metadata: map[string]string{"paddock_agent_id": "agt_contract2", "paddock_env": env}}); Sort(err) != Refused {
			t.Fatalf("a second create while one sandbox exists = %q, %v; want: %s", other, err, Refused)
		}
	} else {
		others = append(others, create(t, s, "agt_contract2", newKey()))
	}
	lists(t, s, map[string]string{"paddock_agent_id": "agt_contract1", "paddock_env": env}, id)
	lists(t, s, map[string]string{"paddock_env": env}, append(others, id)...)
	if found, err := s.Provider.List(ctx, map[string]string{"paddock_env": "elsewhere"}); err != nil || len(found) != 0 {
		t.Fatalf("List other env = %+v, %v", found, err)
	}
	sb, err := s.Provider.KeepAlive(ctx, id)
	if err != nil || sb.State != sandbox.StateRunning {
		t.Fatalf("KeepAlive = %+v, %v", sb, err)
	}
}

const (
	NotFound = "not found"
	Refused  = "refused"
	Again    = "another try may do"
)

// Sort names what an error says about another try.
func Sort(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, sandbox.ErrNotFound):
		return NotFound
	case sandbox.Reason(err) != "":
		return Refused
	}
	return Again
}

func testErrors(t *testing.T, s Setup) {
	ctx := context.Background()
	id := create(t, s, "agt_errors", newKey())
	if err := s.Provider.Kill(ctx, id); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if _, err := s.Provider.KeepAlive(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive of a killed sandbox = %v, want not found", err)
	}
	if s.Unreachable == nil {
		return
	}
	if _, err := s.Unreachable.KeepAlive(ctx, id); Sort(err) != Again {
		t.Fatalf("KeepAlive with the backend out of reach = %v, want: %s", err, Again)
	}
	if _, err := s.Unreachable.List(ctx, map[string]string{"paddock_env": env}); Sort(err) != Again {
		t.Fatalf("List with the backend out of reach = %v, want: %s", err, Again)
	}
}

func waitState(t *testing.T, p sandbox.Provider, id string, want sandbox.State) sandbox.Sandbox {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		sb, err := p.KeepAlive(context.Background(), id)
		if err != nil {
			t.Fatalf("KeepAlive: %v", err)
		}
		if sb.State == want {
			return sb
		}
		if time.Now().After(deadline) {
			t.Fatalf("state %s, want %s", sb.State, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func ready(t *testing.T, s Setup, id string) {
	t.Helper()
	if s.Supervise != nil {
		s.Supervise(t, id)
	}
	waitState(t, s.Provider, id, sandbox.StateRunning)
	res, err := s.Provider.RunRoot(context.Background(), id, "true")
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunRoot in the resumed sandbox = %+v, %v", res, err)
	}
}

func testPauseResumeReboot(t *testing.T, s Setup) {
	ctx := context.Background()
	p := s.Provider
	id := create(t, s, "agt_resume", newKey())
	const kept = "/etc/paddock/conformance-kept"
	place(t, p, id, kept, "kept")
	if _, err := p.KeepAlive(ctx, id); err != nil {
		t.Fatalf("KeepAlive: %v", err)
	}
	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	waitState(t, p, id, sandbox.StatePaused)
	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause again: %v", err)
	}
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StatePaused {
		t.Fatalf("KeepAlive of a paused sandbox = %+v, %v; want it reported paused", sb, err)
	}
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	ready(t, s, id)
	if f, err := s.Inspect(ctx, id, kept); err != nil || f.Data != "kept" {
		t.Fatalf("the file after resume = %+v, %v", f, err)
	}
	for _, state := range []sandbox.State{sandbox.StateRunning, sandbox.StatePaused} {
		file := kept + "-" + string(state)
		place(t, p, id, file, "late")
		if state == sandbox.StatePaused {
			if err := p.Pause(ctx, id); err != nil {
				t.Fatalf("Pause: %v", err)
			}
		}
		if err := p.Reboot(ctx, id); err != nil {
			t.Fatalf("Reboot of a %s sandbox: %v", state, err)
		}
		if _, err := p.Resume(ctx, id); err != nil {
			t.Fatalf("Resume after the reboot of a %s sandbox: %v", state, err)
		}
		ready(t, s, id)
		if f, err := s.Inspect(ctx, id, file); err != nil || f.Data != "late" {
			t.Errorf("a file written right before the reboot of a %s sandbox = %+v, %v", state, f, err)
		}
	}
}

func testRunRoot(t *testing.T, s Setup) {
	id := create(t, s, "agt_runroot", newKey())
	for _, c := range []struct {
		script string
		want   sandbox.RunResult
		err    error
	}{
		{"echo out; echo err >&2; exit 7", sandbox.RunResult{ExitCode: 7, Stdout: "out\n", Stderr: "err\n"}, nil},
		{fmt.Sprintf("head -c %d /dev/zero | tr '\\0' x", sandbox.MaxOutput), sandbox.RunResult{Stdout: strings.Repeat("x", sandbox.MaxOutput)}, nil},
		{fmt.Sprintf("head -c %d /dev/zero | tr '\\0' x >&2", sandbox.MaxOutput+1), sandbox.RunResult{}, sandbox.ErrOutput},
	} {
		res, err := s.Provider.RunRoot(context.Background(), id, `cd "`+sandbox.ScriptRoot+`/"; `+c.script)
		if !errors.Is(err, c.err) || res != c.want {
			t.Errorf("%s = %d, %.20q (%d bytes), %.20q (%d bytes), %v", c.script, res.ExitCode, res.Stdout, len(res.Stdout), res.Stderr, len(res.Stderr), err)
		}
	}
}

func testFiles(t *testing.T, s Setup) {
	ctx := context.Background()
	p := s.Provider
	id := create(t, s, "agt_files", newKey())
	upload, err := p.Upload(ctx, id, []byte("exit 9"))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	file := `"` + sandbox.ScriptRoot + upload + `"`
	if res, err := p.RunRoot(ctx, id, `stat -c %a -- `+file+` "$(dirname `+file+`)"`); err != nil || !strings.Contains(res.Stdout, "00\n") {
		t.Errorf("the modes of an upload and of its directory = %+v, %v; want one of the two closed to all but its owner", res, err)
	}
	if res, err := p.RunRoot(ctx, id, sandbox.Run(upload, "echo after")); err != nil || res.ExitCode != 9 || res.Stdout != "" {
		t.Errorf("an upload that fails = %+v, %v; want exit 9, and nothing run after it", res, err)
	}
	long, odd := strings.Repeat("old content ", 100), "it's \\n \"$HOME\" `id` %s\n\n"
	for _, f := range []sandbox.Files{
		{Env: []string{"OLD=" + long}, Keys: long},
		{Env: []string{"ODD=" + odd, "HERE=/etc/paddock", "GONE=/etc/paddock/gone"}, Keys: long},
		{Keys: odd},
	} {
		if err := Write(ctx, p, id, f); err != nil {
			t.Fatalf("write the files: %v", err)
		}
	}
	for path, want := range map[string]string{sandboxlayout.DaemonEnv: "ODD=" + odd + "\nHERE=/etc/paddock\n", sandboxlayout.RuntimeKeys: odd} {
		if f, err := s.Inspect(ctx, id, path); err != nil || f != (File{Data: want, Mode: 0o644, Owner: s.RootOwner}) {
			t.Errorf("%s = %+v, %v; want %q, mode 0644, owner %s", path, f, err, want, s.RootOwner)
		}
	}
	left := `cd "` + sandbox.ScriptRoot + sandboxlayout.ConfigDir + `" && ls -A . credentials "$(dirname ` + file + `)" | grep -e upload -e '[.][0-9]'; true`
	if res, err := p.RunRoot(ctx, id, left); err != nil || res.Stdout != "" {
		t.Errorf("left after the files were written: %+v, %v", res, err)
	}
}

func testConnect(t *testing.T, s Setup) {
	ctx := context.Background()
	id := create(t, s, "agt_connect", newKey())
	if s.Listen == nil {
		testConnectService(t, s, id)
		return
	}
	ln := s.Listen(t, id)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
			}()
		}
	}()
	c, err := s.Provider.Connect(ctx, id)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Minute))
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "ping" {
		t.Fatalf("read %q, %v", got, err)
	}
}

func testConnectService(t *testing.T, s Setup, id string) {
	ctx := context.Background()
	seed, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := signedtoken.ParseKeys(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(ctx, s.Provider, id, sandbox.Files{Env: []string{"PADDOCK_AGENT_ID=agt_connect"}, Keys: keys.PublicKeys()}); err != nil {
		t.Fatalf("write the daemon's files: %v", err)
	}
	sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	res, err := s.Provider.RunRoot(sctx, id, daemonrelease.SuperviseScript(sandbox.ScriptRoot+sandboxlayout.BinDir+"/current/paddockd", 0, "", false))
	cancel()
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("paddockd supervise = %+v, %v", res, err)
	}
	cred, err := keys.Issue(signedtoken.AudienceSandbox, "agt_connect", "", time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient("passthrough:///"+id,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return s.Provider.Connect(ctx, id) }))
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
			log, _ := s.Provider.RunRoot(ctx, id, `tail -n 50 "`+sandbox.ScriptRoot+`/var/lib/paddock/log/supervisor.log" "`+sandbox.ScriptRoot+`/var/lib/paddock/log/supervisor.out"`)
			t.Fatalf("ListEntries through Connect: %v; the supervisor's log: %s", err, log.Stdout)
		}
	}
}

func readSecrets(t *testing.T, s Setup, id string) secretenv.Secrets {
	t.Helper()
	f, err := s.Inspect(context.Background(), id, sandbox.SecretsPath)
	if err != nil {
		t.Fatalf("inspect %s: %v", sandbox.SecretsPath, err)
	}
	if f.Mode != 0o600 || f.Owner != s.RootOwner {
		t.Fatalf("%s mode %v owner %s, want 0600 and %s", sandbox.SecretsPath, f.Mode, f.Owner, s.RootOwner)
	}
	var out secretenv.Secrets
	if err := json.Unmarshal([]byte(f.Data), &out); err != nil {
		t.Fatalf("decode %s: %v", sandbox.SecretsPath, err)
	}
	return out
}

func checkCredentials(t *testing.T, s Setup, id string, got secretenv.Secrets, tokens map[string]string) {
	t.Helper()
	ctx := context.Background()
	if len(got.Credentials) != len(tokens) {
		t.Fatalf("credentials %+v, want %d", got.Credentials, len(tokens))
	}
	for _, c := range got.Credentials {
		token, ok := tokens[c.Audience]
		if !ok {
			t.Fatalf("credential %s was not set", c.Audience)
		}
		f, err := s.Inspect(ctx, id, sandboxlayout.CredentialsDir+c.Audience)
		switch {
		case c.Injected && !errors.Is(err, fs.ErrNotExist):
			t.Fatalf("the injected %s credential has a file: %+v, %v", c.Audience, f, err)
		case !c.Injected && (err != nil || f.Data != token || f.Mode != 0o600 || f.Owner != s.RootOwner):
			t.Fatalf("the %s credential's file = %+v, %v", c.Audience, f, err)
		}
	}
}

func testSecrets(t *testing.T, s Setup) {
	ctx := context.Background()
	p := s.Provider
	id := create(t, s, "agt_secrets", newKey())
	first := sandbox.Secrets{
		Credentials: []sandbox.Credential{
			{Audience: "gateway", Host: "gateway.conformance.test", Token: "dummy-token-g1"},
			{Audience: "models", Host: "models.conformance.test", Token: "dummy-token-m1"},
		},
		Bound: []sandbox.BoundSecret{{Name: "CONFORMANCE_TOKEN", Value: "dummy-1", Headers: []sandbox.BoundHeader{
			{Host: "api.conformance.test", Header: "Authorization", Auth: "bearer", HeaderValue: "Bearer dummy-1"},
		}}},
	}
	if err := Write(ctx, p, id, sandbox.Files{Secrets: first}); err != nil {
		t.Fatalf("write the secrets: %v", err)
	}
	got := readSecrets(t, s, id)
	checkCredentials(t, s, id, got, map[string]string{"gateway": "dummy-token-g1", "models": "dummy-token-m1"})
	if len(got.Secrets) != 1 || got.Secrets[0].Name != "CONFORMANCE_TOKEN" || len(got.Secrets[0].Hosts) != 1 {
		t.Fatalf("secrets %+v", got.Secrets)
	}
	sec, h := got.Secrets[0], got.Secrets[0].Hosts[0]
	if h.Host != "api.conformance.test" || h.Header != "Authorization" || h.Auth != "bearer" {
		t.Fatalf("host %+v", h)
	}
	if want := map[bool]string{true: secretenv.Placeholder("CONFORMANCE_TOKEN"), false: "dummy-1"}[h.Injected]; sec.Value != want {
		t.Fatalf("the secret's value %q with the header injected %v, want %q", sec.Value, h.Injected, want)
	}

	if err := Write(ctx, p, id, sandbox.Files{Secrets: sandbox.Secrets{Credentials: []sandbox.Credential{
		{Audience: "gateway", Host: "gateway.conformance.test", Token: "dummy-token-g2"},
	}}}); err != nil {
		t.Fatalf("write the secrets again: %v", err)
	}
	got = readSecrets(t, s, id)
	checkCredentials(t, s, id, got, map[string]string{"gateway": "dummy-token-g2"})
	if len(got.Secrets) != 0 {
		t.Fatalf("secrets after the replacement %+v, want none", got.Secrets)
	}
	if f, err := s.Inspect(ctx, id, sandboxlayout.CredentialsDir+"models"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the dropped models credential's file = %+v, %v", f, err)
	}
}

func testKill(t *testing.T, s Setup) {
	ctx := context.Background()
	p := s.Provider
	id := create(t, s, "agt_kill", newKey())
	if err := p.Kill(ctx, id); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if _, err := p.KeepAlive(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive after Kill = %v, want not found", err)
	}
	if err := p.Kill(ctx, id); err != nil {
		t.Fatalf("Kill again: %v", err)
	}
	if _, err := p.Resume(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Resume after Kill = %v, want not found", err)
	}
	lists(t, s, map[string]string{"paddock_agent_id": "agt_kill", "paddock_env": env})
}
