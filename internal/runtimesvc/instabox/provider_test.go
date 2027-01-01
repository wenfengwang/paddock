// SPDX-License-Identifier: AGPL-3.0-only

package instabox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox/instaboxfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

func newFake(t *testing.T) (*instaboxfake.Fake, *instabox.Provider) {
	t.Helper()
	fake := instaboxfake.New()
	t.Cleanup(fake.Close)
	return fake, fake.Provider()
}

func inspect(fake *instaboxfake.Fake) func(ctx context.Context, id, p string) (sandboxtest.File, error) {
	return func(_ context.Context, id, p string) (sandboxtest.File, error) {
		data, mode, owner, err := fake.File(id, p)
		return sandboxtest.File{Data: string(data), Mode: mode, Owner: owner}, err
	}
}

func create(t *testing.T, p *instabox.Provider) string {
	t.Helper()
	ctx := context.Background()
	id, err := p.Create(ctx, sandbox.CreateRequest{Image: "sn_img", Key: "k", Metadata: map[string]string{"paddock_agent_id": "agt_1", "paddock_env": "test"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatalf("Resume after Create: %v", err)
	}
	return id
}

func TestProviderContract(t *testing.T) {
	for _, polls := range []int{0, 3} {
		sandboxtest.Run(t, func(t *testing.T) sandboxtest.Setup {
			fake, p := newFake(t)
			fake.Polls = polls
			unreachable := instabox.NewProvider(instaboxfake.Key, "http://127.0.0.1:1", http.DefaultClient, releasefake.Releases())
			return sandboxtest.Setup{Provider: p, Image: "sn_img", Unreachable: unreachable,
				Inspect: inspect(fake), RootOwner: "root", Listen: func(_ *testing.T, id string) net.Listener { return fake.Listen(id) }}
		})
	}
}

func TestProviderCreatesFromTheSnapshotWithoutSecrets(t *testing.T) {
	ctx := context.Background()
	fake, p := newFake(t)
	id, err := p.Create(ctx, sandbox.CreateRequest{Image: "sn_img", Key: "k1", Metadata: map[string]string{"paddock_agent_id": "agt_1"}})
	if err != nil {
		t.Fatal(err)
	}
	m := fake.Machine(id)
	if m.Snapshot != "sn_img" || m.Vault == nil || *m.Vault || m.Secrets == nil || len(m.Secrets) != 0 {
		t.Fatalf("machine = %+v", m)
	}
	if m.VCPUs != 4 || m.MemMiB != 8192 || m.MaxRunMinutes != -1 || m.AutoSuspend == nil || *m.AutoSuspend != 0 {
		t.Fatalf("the machine is not at its snapshot's size, or a max run or an idle pause was left on: %+v", m)
	}
	if m.State != "creating" {
		t.Fatalf("Create waited for the machine: %s", m.State)
	}

	fake.FreePlan = true
	if _, err := p.Create(ctx, sandbox.CreateRequest{Image: "sn_img", Key: "k3", Metadata: map[string]string{"paddock_agent_id": "agt_3"}}); err == nil {
		t.Fatal("a plan that refuses an unlimited max run and no idle pause created a machine")
	}

	fake.FreePlan, fake.ClampPlan = false, true
	if _, err := p.Create(ctx, sandbox.CreateRequest{Image: "sn_img", Key: "k4", Metadata: map[string]string{"paddock_agent_id": "agt_4"}}); err == nil {
		t.Fatal("a plan that clamps the max run and the idle pause created a machine")
	}
	if left := mustList(t, p, map[string]string{"paddock_agent_id": "agt_4"}); len(left) != 0 {
		t.Fatalf("the clamped machine was kept: %+v", left)
	}
}

func TestProviderLifecycle(t *testing.T) {
	ctx := context.Background()
	fake, p := newFake(t)
	fake.Polls = 2
	id := create(t, p)
	m := fake.Machine(id)
	if m.State != "running" || !m.DataMoved {
		t.Fatalf("after Resume: %+v", m)
	}
	if _, ok := m.Leases[instabox.LeaseID]; !ok {
		t.Fatal("Resume took no activity lease")
	}
	if err := p.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	m = fake.Machine(id)
	if m.State != "suspended" || len(m.Leases) != 0 {
		t.Fatalf("after Pause: %+v", m)
	}
	fake.SetState(id, "stopped")
	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause of a stopped machine: %v", err)
	}
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatalf("Resume of a stopped machine: %v", err)
	}
	var lifecycle []string
	for _, r := range fake.Requests() {
		for _, op := range []string{"/suspend", "/resume", "/start", "activity-leases"} {
			if strings.HasSuffix(r, op) || strings.Contains(r, op+"/") {
				lifecycle = append(lifecycle, r[:strings.Index(r, " ")]+" "+op)
			}
		}
	}
	want := []string{"PUT activity-leases", "DELETE activity-leases", "POST /suspend", "POST /start", "PUT activity-leases"}
	if !slices.Equal(lifecycle, want) {
		t.Fatalf("lifecycle calls = %q, want %q", lifecycle, want)
	}
	if err := p.Kill(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.KeepAlive(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive after Kill = %v", err)
	}
}

func TestProviderMapsStates(t *testing.T) {
	ctx := context.Background()
	fake, p := newFake(t)
	for _, c := range []struct {
		state string
		want  sandbox.State
		err   string
	}{
		{"creating", sandbox.StateRunning, sandboxtest.Again},
		{"starting", sandbox.StateRunning, sandboxtest.Again},
		{"running", sandbox.StateRunning, ""},
		{"resuming", sandbox.StateRunning, sandboxtest.Again},
		{"suspending", sandbox.StatePaused, ""},
		{"suspended", sandbox.StatePaused, ""},
		{"stopping", sandbox.StatePaused, ""},
		{"stopped", sandbox.StatePaused, ""},
		{"error", sandbox.StatePaused, ""},
		{"deleting", sandbox.StatePaused, sandboxtest.NotFound},
		{"deleted", sandbox.StatePaused, sandboxtest.NotFound},
	} {
		id := "m_" + c.state
		fake.AddMachine(instaboxfake.Machine{ID: id, State: c.state, Metadata: map[string]string{"paddock_env": "states", "s": c.state}})
		if sb, err := p.KeepAlive(ctx, id); sandboxtest.Sort(err) != c.err || sb.State != c.want || sb.Reported != c.state {
			t.Errorf("%s: KeepAlive = %+v, %v; want %s reported as %s, and the error %q", c.state, sb, err, c.want, c.state, c.err)
		}
	}
	found, err := p.List(ctx, map[string]string{"paddock_env": "states"})
	if err != nil || len(found) != 9 {
		t.Fatalf("List over pages = %d machines, %v; want the 9 not being deleted", len(found), err)
	}
}

func TestProviderKeepAlive(t *testing.T) {
	ctx := context.Background()
	fake, p := newFake(t)
	id := create(t, p)
	sb, err := p.KeepAlive(ctx, id)
	if err != nil || sb.State != sandbox.StateRunning || !sb.RunEnd.IsZero() {
		t.Fatalf("KeepAlive = %+v, %v; want running with no run end", sb, err)
	}
	if exp := fake.Machine(id).Leases[instabox.LeaseID]; exp.Sub(time.Now()) < instabox.LeaseTTL-time.Minute {
		t.Fatalf("lease until %v", exp)
	}
	fake.SetState(id, "suspended")
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StatePaused {
		t.Fatalf("KeepAlive of a paused machine = %+v, %v; want it reported paused", sb, err)
	}
	if _, err := p.KeepAlive(ctx, "m_missing"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive of a missing machine = %v", err)
	}
}

func TestProviderClassifiesErrors(t *testing.T) {
	for _, c := range []struct {
		answer sandbox.Answer
		want   string
		name   string
	}{
		{sandbox.Answer{Status: http.StatusNotFound, Code: "not_found"}, sandboxtest.NotFound, "not found"},
		{sandbox.Answer{Status: http.StatusNotFound, Code: "missing_parent"}, sandboxtest.Again, "a file's missing directory"},
		{sandbox.Answer{Status: http.StatusUnauthorized, Code: "invalid_key"}, sandboxtest.Refused, "auth"},
		{sandbox.Answer{Status: http.StatusForbidden, Code: "missing_scope"}, sandboxtest.Refused, "scope"},
		{sandbox.Answer{Status: http.StatusPaymentRequired, Code: "credit_exhausted"}, sandboxtest.Refused, "quota"},
		{sandbox.Answer{Status: http.StatusTooManyRequests, Code: "rate_limited", Again: true}, sandboxtest.Again, "rate limit"},
		{sandbox.Answer{Status: http.StatusServiceUnavailable, Code: "no_capacity", Again: true}, sandboxtest.Again, "capacity"},
		{sandbox.Answer{Status: http.StatusConflict, Code: "machine_cooldown", Again: true}, sandboxtest.Again, "cooldown"},
		{sandbox.Answer{Status: http.StatusInternalServerError, Code: "internal"}, sandboxtest.Again, "a fault of InstaBox's own"},
		{sandbox.Answer{Status: http.StatusBadRequest, Code: "spec_not_allowed"}, sandboxtest.Refused, "refused"},
	} {
		fake, p := newFake(t)
		fake.Fail = func(*http.Request) *sandbox.Answer { return &c.answer }
		if _, err := p.Create(context.Background(), sandbox.CreateRequest{Image: "sn_img", Key: "k"}); sandboxtest.Sort(err) != c.want {
			t.Errorf("%s: %v, want: %s", c.name, err, c.want)
		}
	}
}

type answers func(w http.ResponseWriter, r *http.Request)

func (a answers) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	a(w, r)
	return w.Result(), nil
}

func TestProviderTakesOnlyInstaBoxsOwnNotFound(t *testing.T) {
	p := instabox.NewProvider(instaboxfake.Key, "", &http.Client{Transport: answers(http.NotFound)}, releasefake.Releases())
	if _, err := p.KeepAlive(context.Background(), "m_1"); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("a proxy's 404 = %v, want: %s", err, sandboxtest.Again)
	}
}

func TestProviderDoesNotShowTheKey(t *testing.T) {
	fake, _ := newFake(t)
	p := instabox.NewProvider("ibk_wrong", "", fake.Client(), releasefake.Releases())
	_, err := p.List(context.Background(), nil)
	if sandboxtest.Sort(err) != sandboxtest.Refused || strings.Contains(err.Error(), "ibk_wrong") || !strings.Contains(err.Error(), "invalid_key") {
		t.Fatalf("List with a bad key = %v", err)
	}
	if n := len(fake.Requests()); n != 1 {
		t.Fatalf("%d requests", n)
	}
}

func TestProviderLetsAnotherOperationEndFirst(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		op   func(p *instabox.Provider, id string) error
		want string
	}{
		{"pause", func(p *instabox.Provider, id string) error { return p.Pause(ctx, id) }, "suspended"},
		{"kill", func(p *instabox.Provider, id string) error { return p.Kill(ctx, id) }, ""},
	} {
		fake, p := newFake(t)
		id := create(t, p)
		conflicts, waits := 0, []string{}
		fake.Fail = func(r *http.Request) *sandbox.Answer {
			switch {
			case strings.HasPrefix(r.URL.Path, "/v1/operations/"):
				waits = append(waits, r.URL.Query().Get("wait"))
			case strings.HasSuffix(r.URL.Path, "/suspend"), r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, id):
				if conflicts++; conflicts == 1 {
					return &sandbox.Answer{Status: http.StatusConflict, Code: "operation_conflict", Again: true}
				}
			}
			return nil
		}
		fake.Polls = 2
		if err := c.op(p, id); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		state := ""
		if m := fake.Machine(id); m != nil {
			state = m.State
		}
		if state != c.want || conflicts != 2 || !slices.Equal(waits, []string{"25s", "25s"}) {
			t.Fatalf("%s: state %q after %d calls, waits %q", c.name, state, conflicts, waits)
		}
	}
}

func TestProviderReadsWhatACommandPrints(t *testing.T) {
	mib := strings.Repeat("x", sandbox.MaxOutput)
	for _, c := range []struct {
		name, body string
		want       sandbox.RunResult
		err        string
	}{
		{"output", ": ping\n\nevent: stdout\ndata: {\"data\":\"a\\nb\"}\n\nevent: stderr\ndata: {\"data\":\"e\"}\n\nevent: stdout\ndata: {\"data\":\"c\"}\n\nevent: exit\ndata: {\"exitCode\":3,\"stdout\":\"\",\"stderr\":\"\",\"timedOut\":false,\"truncated\":false}\n\n",
			sandbox.RunResult{ExitCode: 3, Stdout: "a\nbc", Stderr: "e"}, ""},
		{"error", "event: stdout\ndata: {\"data\":\"x\"}\n\nevent: error\ndata: {\"error\":{\"code\":\"host_unavailable\",\"message\":\"gone\",\"retryable\":true}}\n\n",
			sandbox.RunResult{}, "host_unavailable gone"},
		{"no stream", "{\"exitCode\":3,\"stdout\":\"a\\nb\",\"stderr\":\"e\"}\n", sandbox.RunResult{ExitCode: 3, Stdout: "a\nb", Stderr: "e"}, ""},
		{"cut", "event: stdout\ndata: {\"data\":\"x\"}\n\n", sandbox.RunResult{}, "stream ended"},
		{"more than 1 MiB", "event: stdout\ndata: {\"data\":\"" + mib + "\"}\n\nevent: stdout\ndata: {\"data\":\"x\"}\n\nevent: exit\ndata: {\"exitCode\":0}\n\n",
			sandbox.RunResult{}, sandbox.ErrOutput.Error()},
		{"cut by InstaBox", "event: stdout\ndata: {\"data\":\"x\"}\n\nevent: exit\ndata: {\"exitCode\":0,\"truncated\":true}\n\n", sandbox.RunResult{}, sandbox.ErrOutput.Error()},
	} {
		hc := &http.Client{Transport: answers(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Accept") != "text/event-stream" {
				t.Errorf("Accept %q", r.Header.Get("Accept"))
			}
			if c.body[0] != '{' {
				w.Header().Set("Content-Type", "text/event-stream")
			}
			io.WriteString(w, c.body)
		})}
		res, err := instabox.NewProvider("k", "", hc, nil).RunRoot(context.Background(), "m_1", "x")
		if res != c.want || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %.100q, %v; want %+v, %q", c.name, res.Stdout, err, c.want, c.err)
		}
		if c.name == "cut" && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("a cut stream is not an unexpected EOF: %v", err)
		}
	}
}

func TestProviderRunReturnsWhenTheContextEnds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: stdout\ndata: {\"data\":\"x\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := instabox.NewProvider("key", srv.URL, srv.Client(), nil).RunRoot(ctx, "m1", "x")
	if sandboxtest.Sort(err) != sandboxtest.Again || time.Since(start) > time.Minute {
		t.Fatalf("a command that never ends = %v after %s", err, time.Since(start))
	}
}

func TestProviderLeavesARetryableRefusalToTheLifecycle(t *testing.T) {
	ctx := context.Background()
	fake, p := newFake(t)
	fake.Polls = 1
	id := create(t, p)
	if err := p.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	resumes := 0
	fake.Fail = func(r *http.Request) *sandbox.Answer {
		if strings.HasSuffix(r.URL.Path, "/resume") {
			resumes++
			if resumes == 1 {
				return &sandbox.Answer{Status: http.StatusConflict, Code: "machine_cooldown", Again: true}
			}
		}
		return nil
	}
	if _, err := p.Resume(ctx, id); sandboxtest.Sort(err) != sandboxtest.Again || resumes != 1 {
		t.Fatalf("Resume refused once = %v after %d calls; want one call, and: %s", err, resumes, sandboxtest.Again)
	}
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatalf("Resume after the refusal: %v", err)
	}
}

func TestProviderCreateIsIdempotentByKey(t *testing.T) {
	ctx := context.Background()
	fake, p := newFake(t)
	req := sandbox.CreateRequest{Image: "sn_img", Metadata: map[string]string{"paddock_agent_id": "agt_1"}, Key: "op-1"}
	a, err := p.Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.Create(ctx, req)
	if err != nil || a != b {
		t.Fatalf("a repeated create = %q, %v; want %q", b, err, a)
	}
	req.Metadata = map[string]string{"paddock_agent_id": "agt_2"}
	if _, err := p.Create(ctx, req); sandboxtest.Sort(err) != sandboxtest.Again || !strings.Contains(err.Error(), "idempotency_conflict") {
		t.Fatalf("the key reused for another create = %v, want a conflict worth another try", err)
	}
	creates := 0
	for _, r := range fake.Requests() {
		if strings.HasPrefix(r, "POST ") {
			creates++
		}
	}
	if creates != 3 {
		t.Fatalf("%d create requests in %v", creates, fake.Requests())
	}
}

func TestAnUploadIsRunAsRootAndLeavesNothing(t *testing.T) {
	ctx := context.Background()
	fake, p := newFake(t)
	id := create(t, p)
	if _, err := p.Upload(ctx, id, []byte("never run")); err != nil {
		t.Fatal(err)
	}
	upload, err := sandbox.Files{Keys: "k"}.Upload(ctx, p, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, mode, _, err := fake.File(id, upload); err != nil || mode != 0o600 {
		t.Fatalf("the upload %v, %v; want mode 0600", mode, err)
	}
	if res, err := p.RunRoot(ctx, id, sandbox.Run(upload, "")); err != nil || res.ExitCode != 0 {
		t.Fatalf("run the upload: %+v, %v", res, err)
	}
	if left, _ := filepath.Glob(filepath.Join(fake.Root(id), "tmp", ".paddock-*")); len(left) != 0 {
		t.Fatalf("uploads left: %v", left)
	}
	execs := fake.Execs()
	if last := execs[len(execs)-1]; last.User != "root" || !slices.Equal(last.Argv, []string{"/bin/bash", "-c", sandbox.Run(upload, "")}) {
		t.Fatalf("the last exec = %+v", last)
	}
}

func TestProviderRunRootRunsBashAsRoot(t *testing.T) {
	ctx := context.Background()
	fake, p := newFake(t)
	var got instaboxfake.Exec
	fake.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		got = instaboxfake.Exec{ID: id, User: user, Argv: argv}
		return sandbox.RunResult{Stdout: "ran"}, true
	}
	id := create(t, p)
	res, err := p.RunRoot(ctx, id, "echo ran")
	if err != nil || res.Stdout != "ran" {
		t.Fatalf("RunRoot = %+v, %v", res, err)
	}
	if got.User != "root" || !slices.Equal(got.Argv, []string{"/bin/bash", "-c", "echo ran"}) {
		t.Fatalf("exec = %+v", got)
	}
}

func TestProviderRebootKillsEveryProcess(t *testing.T) {
	ctx := context.Background()
	fake, p := newFake(t)
	id := create(t, p)
	for i, asleep := range []bool{false, true} {
		if asleep {
			if err := p.Pause(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		if err := p.Reboot(ctx, id); err != nil {
			t.Fatalf("Reboot, asleep %v: %v", asleep, err)
		}
		if m := fake.Machine(id); m.Reboots != i+1 || m.State != "running" {
			t.Fatalf("asleep %v: %d reboots, the machine is %s", asleep, m.Reboots, m.State)
		}
		execs := fake.Execs()
		last := execs[len(execs)-1]
		if !strings.HasPrefix(last.Argv[2], "for p in $(ps -eo pid=)") || last.User != "root" {
			t.Fatalf("Reboot, asleep %v, ran %+v", asleep, last)
		}
	}
}

func TestProviderInjectsNothing(t *testing.T) {
	ctx := context.Background()
	fake, p := newFake(t)
	id := create(t, p)
	h := secretenv.SecretHost{Host: "api.example.com"}
	err := sandboxtest.Write(ctx, p, id, sandbox.Files{Secrets: sandbox.Secrets{
		Credentials: []sandbox.Credential{{Audience: "gateway", Host: "gateway.example.com", Token: "tok-g"}},
		Bound: []sandbox.BoundSecret{{Name: "DEPLOY_TOKEN", Value: "real", Headers: []sandbox.BoundHeader{{Host: h.Host, Header: h.HeaderName(), Auth: h.AuthKind(),
			HeaderValue: h.HeaderValue("real")}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if data, mode, owner, err := fake.File(id, sandboxlayout.CredentialsDir+"gateway"); err != nil || string(data) != "tok-g" || mode != 0o600 || owner != "root" {
		t.Fatalf("credential file %q %v %s, %v", data, mode, owner, err)
	}
	data, mode, owner, err := fake.File(id, sandbox.SecretsPath)
	if err != nil || mode != 0o600 || owner != "root" {
		t.Fatalf("%s %v %s, %v", sandbox.SecretsPath, mode, owner, err)
	}
	var got secretenv.Secrets
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Credentials[0].Injected || got.Secrets[0].Value != "real" || got.Secrets[0].Hosts[0].Injected {
		t.Fatalf("secrets.json = %s", data)
	}
	if err := sandboxtest.Write(ctx, p, id, sandbox.Files{}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := fake.File(id, sandboxlayout.CredentialsDir+"gateway"); !os.IsNotExist(err) && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the dropped credential's file: %v", err)
	}
}

type recording struct {
	*instaboxfake.Fake
	dialed *[]string
}

func (r recording) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Upgrade") == "websocket" {
		*r.dialed = append(*r.dialed, req.URL.String())
	}
	return r.Fake.RoundTrip(req)
}

func TestProviderConnectThroughThePublicPort(t *testing.T) {
	fake, p := newFake(t)
	fake.PortDomain = "ports.test"
	hc, dialed := fake.Client(), []string{}
	hc.Transport = recording{fake, &dialed}
	p = instabox.NewProvider(instaboxfake.Key, "", hc, releasefake.Releases())
	id := create(t, p)
	l := fake.Listen(id)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("hi"))
			c.Close()
		}
	}()
	ctx := context.Background()
	want := fmt.Sprintf("https://%d-%s.ports.test/grpc", sandboxlayout.ServicePort, strings.TrimPrefix(id, "m_"))
	for range 2 {
		c, err := p.Connect(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 2)
		if _, err := c.Read(b); err != nil || string(b) != "hi" {
			t.Fatalf("read %q, %v", b, err)
		}
		c.Close()
	}
	if !slices.Equal(dialed, []string{want, want}) {
		t.Fatalf("dialed %q, want %q twice", dialed, want)
	}
	if !slices.Contains(fake.Requests(), "POST /v1/machines/"+id+"/ports") {
		t.Fatalf("the port was not published: %v", fake.Requests())
	}
	if _, err := p.Connect(ctx, "m_missing"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Connect to a missing machine: %v", err)
	}
}

func mustList(t *testing.T, p *instabox.Provider, md map[string]string) []string {
	t.Helper()
	out, err := p.List(context.Background(), md)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
