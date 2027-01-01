// SPDX-License-Identifier: AGPL-3.0-only

package e2b_test

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

func inspect(fake *e2bfake.Fake) func(ctx context.Context, id, p string) (sandboxtest.File, error) {
	return func(ctx context.Context, id, p string) (sandboxtest.File, error) {
		data, mode, owner, err := fake.File(id, p)
		return sandboxtest.File{Data: string(data), Mode: mode, Owner: owner}, err
	}
}

func refused(ctx context.Context, network, _ string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:1")
}

func TestProviderContract(t *testing.T) {
	sandboxtest.Run(t, func(t *testing.T) sandboxtest.Setup {
		fake := e2bfake.New()
		t.Cleanup(fake.Close)
		return sandboxtest.Setup{
			Provider:    fake.Provider(),
			Image:       "img",
			Unreachable: e2b.NewProvider("key", e2bfake.Domain, &http.Client{Transport: &http.Transport{DialContext: refused}}, releasefake.Releases()),
			Inspect:     inspect(fake),
			RootOwner:   "root",
			Listen:      func(t *testing.T, id string) net.Listener { return fake.Listen(id) },
		}
	})
}

func TestProviderClassifiesErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer sandbox.Answer
		want   string
	}{
		{"not found", sandbox.Answer{Status: http.StatusNotFound}, sandboxtest.NotFound},
		{"a 404 without E2B's body", sandbox.Answer{Status: http.StatusNotFound, Again: true}, sandboxtest.Again},
		{"a rate limit is not failed for good", sandbox.Answer{Status: http.StatusTooManyRequests}, sandboxtest.Again},
		{"auth", sandbox.Answer{Status: http.StatusUnauthorized}, sandboxtest.Refused},
		{"payment required", sandbox.Answer{Status: http.StatusPaymentRequired}, sandboxtest.Refused},
		{"a bad gateway", sandbox.Answer{Status: http.StatusBadGateway, Again: true}, sandboxtest.Again},
		{"a fault of E2B's own", sandbox.Answer{Status: http.StatusInternalServerError}, sandboxtest.Again},
		{"outcome unknown", sandbox.Answer{Status: http.StatusUnprocessableEntity, Code: "idempotency_outcome_unknown"}, sandboxtest.Again},
		{"mismatch", sandbox.Answer{Status: http.StatusConflict, Code: "idempotency_request_mismatch"}, sandboxtest.Again},
		{"in progress", sandbox.Answer{Status: http.StatusConflict, Code: "idempotency_in_progress"}, sandboxtest.Again},
		{"refused", sandbox.Answer{Status: http.StatusBadRequest}, sandboxtest.Refused},
	} {
		fake, p := newProvider(t)
		fake.Fail = func(op, id string) error { return &tc.answer }
		if _, err := p.Create(context.Background(), sandbox.CreateRequest{Image: "img", Key: "k"}); sandboxtest.Sort(err) != tc.want {
			t.Errorf("%s: %v, want: %s", tc.name, err, tc.want)
		}
	}
}

type refuses struct{ status, shouldRetry string }

func (a refuses) RoundTrip(r *http.Request) (*http.Response, error) {
	return http.ReadResponse(bufio.NewReader(strings.NewReader("HTTP/1.1 "+a.status+"\r\nShould-Retry: "+a.shouldRetry+
		"\r\nConnection: close\r\n\r\n"+`{"code":400,"error_code":"sandbox_busy","message":"not now"}`)), r)
}

func TestProviderTriesAgainWhenE2BSaysSo(t *testing.T) {
	for _, tc := range []struct {
		answer refuses
		want   string
	}{
		{refuses{"400 Bad Request", "true"}, sandboxtest.Again},
		{refuses{"404 Not Found", "true"}, sandboxtest.Again},
		{refuses{"401 Unauthorized", "true"}, sandboxtest.Again},
		{refuses{"400 Bad Request", "false"}, sandboxtest.Refused},
		{refuses{"500 Internal Server Error", "false"}, sandboxtest.Again},
	} {
		p := e2b.NewProvider("key", e2bfake.Domain, &http.Client{Transport: tc.answer}, releasefake.Releases())
		_, err := p.Resume(context.Background(), "sbx_1")
		if sandboxtest.Sort(err) != tc.want || !strings.Contains(err.Error(), "sandbox_busy not now") {
			t.Errorf("%+v = %v; want: %s", tc.answer, err, tc.want)
		}
	}
}

func lifecycleCalls(fake *e2bfake.Fake) []string {
	var out []string
	for _, c := range fake.Calls() {
		if !strings.HasPrefix(c, "run ") {
			out = append(out, c)
		}
	}
	return out
}

func newProvider(t *testing.T) (*e2bfake.Fake, *e2b.Provider) {
	fake := e2bfake.New()
	t.Cleanup(fake.Close)
	return fake, fake.Provider()
}

func create(t *testing.T, p *e2b.Provider) string {
	t.Helper()
	id, err := p.Create(context.Background(), sandbox.CreateRequest{Image: "img", Key: ids.New("k"), Metadata: map[string]string{"paddock_agent_id": "agt_1"}})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestProviderLifecycle(t *testing.T) {
	ctx := context.Background()
	fake, p := newProvider(t)
	id := create(t, p)
	if b := fake.Box(id); b.Template != "img" || b.Timeout != time.Hour || !b.AutoPause {
		t.Fatalf("box = %+v", b)
	}
	got, err := p.List(ctx, map[string]string{"paddock_agent_id": "agt_1"})
	if err != nil || !slices.Equal(got, []string{id}) {
		t.Fatalf("List = %+v, %v", got, err)
	}
	if err := p.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StatePaused || sb.Reported != "paused" || !sb.RunEnd.IsZero() {
		t.Fatalf("KeepAlive = %+v, %v; want paused without a run end", sb, err)
	}
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	sb, err := p.KeepAlive(ctx, id)
	if err != nil || sb.State != sandbox.StateRunning || sb.RunEnd.Before(time.Now().Add(59*time.Minute)) {
		t.Fatalf("KeepAlive = %+v, %v; want a run end an hour away", sb, err)
	}
	if sb.VCPUs == nil || *sb.VCPUs != e2bfake.VCPUs || sb.MemoryGiB == nil || *sb.MemoryGiB != e2bfake.MemoryGiB {
		t.Fatalf("size %v/%v", sb.VCPUs, sb.MemoryGiB)
	}
	if err := p.Kill(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.KeepAlive(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive after Kill = %v", err)
	}
	if want := []string{"create agt_1", "pause " + id, "resume " + id, "kill " + id}; !slices.Equal(lifecycleCalls(fake), want) {
		t.Fatalf("calls %q, want %q", lifecycleCalls(fake), want)
	}
}

func TestProviderPauseAndKillAnswered409(t *testing.T) {
	ctx := context.Background()
	conflict := &sandbox.Answer{Status: http.StatusConflict, Message: "the sandbox is still resuming"}
	fake, p := newProvider(t)
	id := create(t, p)
	fake.Fail = func(op, _ string) error {
		if op == "pause" || op == "kill" {
			return conflict
		}
		return nil
	}
	if err := p.Pause(ctx, id); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("Pause answered 409 for a running sandbox = %v, want: %s", err, sandboxtest.Again)
	}
	if err := p.Kill(ctx, id); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("Kill answered 409 = %v, want: %s", err, sandboxtest.Again)
	}
	fake.SetState(id, e2b.StatePaused)
	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause answered 409 for a paused sandbox = %v", err)
	}
	fake.Delete(id)
	if err := p.Pause(ctx, id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Pause answered 409 for a sandbox that is gone = %v, want not found", err)
	}
}

func TestProviderIsNotRefusedByEnvd(t *testing.T) {
	ctx := context.Background()
	fake, p := newProvider(t)
	id := create(t, p)
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusBadGateway} {
		fake.Fail = func(op, _ string) error { return &sandbox.Answer{Status: status, Message: "envd"} }
		if _, err := p.RunRoot(ctx, id, "true"); sandboxtest.Sort(err) != sandboxtest.Again {
			t.Errorf("a command that envd answers %d = %v, want: %s", status, err, sandboxtest.Again)
		}
	}
}

func TestProviderListReadsEveryPage(t *testing.T) {
	_, p := newProvider(t)
	want := []string{create(t, p), create(t, p), create(t, p), create(t, p), create(t, p)}
	got, err := p.List(context.Background(), map[string]string{"paddock_agent_id": "agt_1"})
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("List = %q, %v; want %q", got, err, want)
	}
}

func TestProviderDoesNotShowTheKey(t *testing.T) {
	fake := e2bfake.New()
	t.Cleanup(fake.Close)
	fake.APIKey = "right"
	p := e2b.NewProvider("wrong-key", e2bfake.Domain, fake.Client(), releasefake.Releases())
	_, err := p.Create(context.Background(), sandbox.CreateRequest{Image: "img", Key: "k"})
	if sandboxtest.Sort(err) != sandboxtest.Refused || strings.Contains(err.Error(), "wrong-key") {
		t.Fatalf("Create with a bad key = %v", err)
	}
}

type stream struct {
	*e2bfake.Fake
	body func(ctx context.Context) io.Reader
}

func (s stream) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != "/process.Process/Start" {
		return s.Fake.RoundTrip(r)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(s.body(r.Context())), Request: r}, nil
}

func TestProviderReadsWhatACommandPrints(t *testing.T) {
	message := func(flags byte, event string) string {
		var b strings.Builder
		e2bfake.Message(&b, flags, json.RawMessage(event))
		return b.String()
	}
	started, hi := message(0, `{"event":{"start":{"pid":7}}}`), message(0, `{"event":{"data":{"stdout":"aGkK"}}}`)
	half := message(0, `{"event":{"data":{"stderr":"`+base64.StdEncoding.EncodeToString(make([]byte, 600<<10))+`"}}}`)
	for name, tc := range map[string]struct {
		stream string
		want   sandbox.RunResult
		err    string
	}{
		"output and the exit": {started + hi + hi + message(0, `{"event":{"end":{"exitCode":127,"exited":true}}}`) + message(2, `{}`),
			sandbox.RunResult{ExitCode: 127, Stdout: "hi\nhi\n"}, ""},
		"an error of envd":    {started + hi + message(2, `{"error":{"code":"internal","message":"boom"}}`), sandbox.RunResult{}, "boom"},
		"no exit":             {started + hi + message(2, `{}`), sandbox.RunResult{}, "before the process did"},
		"a cut stream":        {started + hi, sandbox.RunResult{}, "before the process did"},
		"more than 1 MiB":     {started + half + half + message(0, `{"event":{"end":{"exitCode":0,"exited":true}}}`), sandbox.RunResult{}, sandbox.ErrOutput.Error()},
		"a message too large": {started + "\x00\xff\xff\xff\xff", sandbox.RunResult{}, sandbox.ErrOutput.Error()},
	} {
		fake, p := newProvider(t)
		id := create(t, p)
		hc := &http.Client{Transport: stream{fake, func(context.Context) io.Reader { return strings.NewReader(tc.stream) }}}
		got, err := e2b.NewProvider("key", e2bfake.Domain, hc, releasefake.Releases()).RunRoot(context.Background(), id, "x")
		if got != tc.want || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

type endless struct{ ctx context.Context }

func (e endless) Read([]byte) (int, error) {
	<-e.ctx.Done()
	return 0, e.ctx.Err()
}

func TestProviderRunReturnsWhenTheContextEnds(t *testing.T) {
	fake, p := newProvider(t)
	id := create(t, p)
	hc := &http.Client{Transport: stream{fake, func(ctx context.Context) io.Reader { return endless{ctx} }}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := e2b.NewProvider("key", e2bfake.Domain, hc, releasefake.Releases()).RunRoot(ctx, id, "sleep infinity")
	if sandboxtest.Sort(err) != sandboxtest.Again || time.Since(start) > time.Minute {
		t.Fatalf("a command that never ends = %v after %s", err, time.Since(start))
	}
}

func TestProviderKeepAliveReportsTheCappedEnd(t *testing.T) {
	fake, p := newProvider(t)
	fake.Cap = 20 * time.Minute
	id := create(t, p)
	sb, err := p.KeepAlive(context.Background(), id)
	want := fake.Box(id).StartedAt.Add(20 * time.Minute)
	if err != nil || !sb.RunEnd.Equal(want) {
		t.Fatalf("KeepAlive = %+v, %v; want the cap, %v", sb, err, want)
	}
}

func TestProviderKeepAliveReportsASandboxPausedAtItsEnd(t *testing.T) {
	fake, p := newProvider(t)
	id := create(t, p)
	fake.Expire(id)
	if sb, err := p.KeepAlive(context.Background(), id); err != nil || sb.State != sandbox.StatePaused {
		t.Fatalf("KeepAlive of a sandbox paused at its end = %+v, %v; want it reported paused", sb, err)
	}
	fake.Delete(id)
	if _, err := p.KeepAlive(context.Background(), id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive of a gone sandbox = %v, want not found", err)
	}
}

func TestProviderResumesAGuestUnresponsiveSnapshotFromDisk(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		known bool
		calls []string
	}{
		{"read from the sandbox", true, []string{"resume-disk sbx"}},
		{"refused by the connect", false, []string{"resume sbx", "resume-disk sbx"}},
	} {
		fake := e2bfake.New()
		t.Cleanup(fake.Close)
		fake.AddBox(e2bfake.Box{ID: "sbx", State: e2b.StatePaused, AutoPause: true})
		fake.SetGuestUnresponsive("sbx")
		hc := fake.Client()
		if !tc.known {
			hc.Transport = hideUnresponsive{fake}
		}
		if _, err := e2b.NewProvider("key", e2bfake.Domain, hc, releasefake.Releases()).Resume(ctx, "sbx"); err != nil {
			t.Fatalf("%s: Resume: %v", tc.name, err)
		}
		if got := lifecycleCalls(fake); !slices.Equal(got, tc.calls) {
			t.Fatalf("%s: calls = %q, want %q", tc.name, got, tc.calls)
		}
		if b := fake.Box("sbx"); b.State != e2b.StateRunning {
			t.Fatalf("%s: box = %+v", tc.name, b)
		}
	}
}

type hideUnresponsive struct{ *e2bfake.Fake }

func (h hideUnresponsive) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := h.Fake.RoundTrip(r)
	if err == nil && r.Method == http.MethodGet {
		body, _ := io.ReadAll(res.Body)
		res.Body = io.NopCloser(bytes.NewReader(bytes.ReplaceAll(body, []byte(`"envdUnresponsiveAtPause":true`), []byte(`"envdUnresponsiveAtPause":false`))))
	}
	return res, err
}

func TestProviderResumeSetsTheCAVariables(t *testing.T) {
	ctx := context.Background()
	fake, p := newProvider(t)
	for _, has := range []bool{false, true} {
		want := "A=1\n"
		if has {
			fake.Image = map[string]string{e2b.SystemCABundle: "ca"}
			want += "NODE_EXTRA_CA_CERTS=" + e2b.SystemCABundle + "\nREQUESTS_CA_BUNDLE=" + e2b.SystemCABundle + "\nSSL_CERT_FILE=" + e2b.SystemCABundle + "\n"
		}
		id := create(t, p)
		res, err := p.Resume(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := sandboxtest.Write(ctx, p, id, sandbox.Files{Env: append([]string{"A=1"}, res.Env...)}); err != nil {
			t.Fatal(err)
		}
		if got, _, _, err := fake.File(id, sandboxlayout.DaemonEnv); err != nil || string(got) != want {
			t.Fatalf("the daemon's environment with a system bundle %v = %q, %v; want %q", has, got, err, want)
		}
	}
}

func TestProviderPutsWhatWasWrittenOnTheDiskBeforeAPause(t *testing.T) {
	ctx := context.Background()
	const said = "/home/user/said"
	for _, tc := range []struct {
		name  string
		do    func(fake *e2bfake.Fake, p *e2b.Provider, id string) error
		calls []string
	}{
		{"a reboot", func(_ *e2bfake.Fake, p *e2b.Provider, id string) error { return p.Reboot(ctx, id) },
			[]string{"run", "pause", "resume-disk"}},
		{"a reboot of a paused sandbox", func(_ *e2bfake.Fake, p *e2b.Provider, id string) error {
			return cmp.Or(p.Pause(ctx, id), p.Reboot(ctx, id))
		}, []string{"run", "pause", "run", "pause", "resume-disk"}},
		{"a pause that E2B can only resume from the disk", func(fake *e2bfake.Fake, p *e2b.Provider, id string) error {
			err := p.Pause(ctx, id)
			fake.SetGuestUnresponsive(id)
			_, rerr := p.Resume(ctx, id)
			return cmp.Or(err, rerr)
		}, []string{"run", "pause", "resume-disk"}},
	} {
		fake, p := newProvider(t)
		id := create(t, p)
		if err := os.WriteFile(filepath.Join(fake.Root(id), said), []byte("yes"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := len(fake.Calls())
		if err := tc.do(fake, p, id); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got, want := strings.Join(fake.Calls()[before:], ","), strings.Join(tc.calls, " "+id+",")+" "+id; got != want {
			t.Errorf("%s: calls %s, want %s", tc.name, got, want)
		}
		if b := fake.Box(id); b.State != e2b.StateRunning || string(b.Files[said]) != "yes" {
			t.Errorf("%s left a sandbox that is %s with %q", tc.name, b.State, b.Files[said])
		}
	}
}

func TestProviderPausesASandboxThatCannotSync(t *testing.T) {
	for name, tc := range map[string]struct {
		sync  func(end <-chan struct{}) (sandbox.RunResult, bool)
		after time.Duration
	}{
		"it fails": {func(<-chan struct{}) (sandbox.RunResult, bool) { return sandbox.RunResult{ExitCode: 1}, true }, 0},
		"it hangs": {func(end <-chan struct{}) (sandbox.RunResult, bool) { <-end; return sandbox.RunResult{}, true }, 30 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake, p := newProvider(t)
				id, end, start := create(t, p), make(chan struct{}), time.Now()
				defer close(end)
				fake.OnRun = func(string, string, []string) (sandbox.RunResult, bool) { return tc.sync(end) }
				if err := p.Pause(t.Context(), id); err != nil || time.Since(start) != tc.after {
					t.Fatalf("Pause = %v after %s, want it done after %s", err, time.Since(start), tc.after)
				}
				if b := fake.Box(id); b.State != e2b.StatePaused {
					t.Fatalf("the sandbox is %s", b.State)
				}
			})
		})
	}
}

func TestProviderCreateSendsTheKey(t *testing.T) {
	ctx := context.Background()
	fake, p := newProvider(t)
	req := sandbox.CreateRequest{Image: "img", Metadata: map[string]string{"paddock_agent_id": "agt_1"}, Key: "k1"}
	first, err := p.Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := p.Create(ctx, req); err != nil || again != first || len(fake.Boxes()) != 1 {
		t.Fatalf("a create retried with its key = %q, %v; boxes %v", again, err, fake.Boxes())
	}
	if fake.Keys()["k1"] != first {
		t.Fatalf("keys %v", fake.Keys())
	}
}

func TestProviderCreateFindsTheSandboxByItsKey(t *testing.T) {
	ctx := context.Background()
	fake, p := newProvider(t)
	fake.IgnoreKeys = true
	req := sandbox.CreateRequest{Image: "img", Metadata: map[string]string{"paddock_agent_id": "agt_1"}, Key: "k1"}
	first, err := p.Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := p.Create(ctx, req); err != nil || again != first || len(fake.Boxes()) != 1 {
		t.Fatalf("a create retried with its key = %q, %v; boxes %v", again, err, fake.Boxes())
	}
	if md := fake.Box(first).Metadata; md[e2b.CreateKeyMetadata] != "k1" || md["paddock_agent_id"] != "agt_1" {
		t.Fatalf("metadata %v", md)
	}
	if req.Metadata[e2b.CreateKeyMetadata] != "" {
		t.Fatalf("the request's metadata changed: %v", req.Metadata)
	}
	other, err := p.Create(ctx, sandbox.CreateRequest{Image: "img", Metadata: map[string]string{"paddock_agent_id": "agt_1"}, Key: "k2"})
	if err != nil || other == first {
		t.Fatalf("a create with another key = %q, %v", other, err)
	}
}

func TestAnUploadIsWrittenWhereOnlyRootCanEnter(t *testing.T) {
	ctx := context.Background()
	for name, was := range map[string]fs.FileMode{"no directory yet": 0, "a directory that is open to all": 0o755} {
		fake, p := newProvider(t)
		id := create(t, p)
		dir := path.Dir(sandbox.UploadPath())
		if was != 0 {
			if err := os.MkdirAll(filepath.Join(fake.Root(id), dir), was); err != nil {
				t.Fatal(err)
			}
		}
		writes := 0
		fake.Fail = func(op, id string) error {
			if op == "write" {
				writes++
				if _, mode, owner, err := fake.File(id, dir); err != nil || mode != 0o700 || owner != "root" {
					t.Errorf("%s: %s when the upload is written: %v %s, %v; want 0700 of root", name, dir, mode, owner, err)
				}
			}
			return nil
		}
		upload, err := p.Upload(ctx, id, []byte("x"))
		if err != nil || writes != 1 || path.Dir(upload) != dir {
			t.Fatalf("%s: Upload = %s, %v after %d writes", name, upload, err, writes)
		}
		if err := p.Pause(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Upload(ctx, id, []byte("x")); err == nil {
			t.Fatal("an upload into a paused sandbox succeeded")
		}
	}
}

func TestProviderConnect(t *testing.T) {
	ctx := context.Background()
	fake, p := newProvider(t)
	id := create(t, p)
	ln := fake.Listen(id)
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		c.Write([]byte("hi"))
		c.Close()
	}()
	c, err := p.Connect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(c); err != nil || string(b) != "hi" {
		t.Fatalf("read %q, %v", b, err)
	}
	if _, err := p.Connect(ctx, "missing"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Connect to a missing sandbox = %v", err)
	}
	if err := p.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Connect(ctx, id); sandboxtest.Sort(err) != sandboxtest.Again {
		t.Fatalf("Connect to a paused sandbox = %v", err)
	}
}

func readSecrets(t *testing.T, fake *e2bfake.Fake, id string) secretenv.Secrets {
	t.Helper()
	data, mode, owner, err := fake.File(id, sandbox.SecretsPath)
	if err != nil || mode != 0o600 || owner != "root" {
		t.Fatalf("secrets.json %v %s, %v", mode, owner, err)
	}
	var s secretenv.Secrets
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestProviderInjectsEverything(t *testing.T) {
	ctx := context.Background()
	fake, p := newProvider(t)
	id := create(t, p)
	stale := filepath.Join(fake.Root(id), sandboxlayout.CredentialsDir, "gateway")
	if err := cmp.Or(os.MkdirAll(filepath.Dir(stale), 0o755), os.WriteFile(stale, []byte("stale"), 0o600)); err != nil {
		t.Fatal(err)
	}
	in := sandbox.Secrets{
		Credentials: []sandbox.Credential{
			{Audience: "gateway", Host: "gw.paddock.test", Token: "tok-g"},
			{Audience: "models", Host: "models.paddock.test", Token: "tok-m"},
			{Audience: "hostless", Token: "tok-h"},
		},
		Bound: []sandbox.BoundSecret{{Name: "GH_TOKEN", Value: "ghp_real", Headers: []sandbox.BoundHeader{
			{Host: "api.github.com", Header: "Authorization", Auth: "bearer", HeaderValue: "Bearer ghp_real"},
			{Host: "uploads.github.com", Header: "Authorization", Auth: "bearer", HeaderValue: "Bearer ghp_real"},
		}}},
	}
	upload, err := sandbox.Files{Secrets: in}.Upload(ctx, p, id)
	if err != nil {
		t.Fatal(err)
	}
	script, _, _, err := fake.File(id, upload)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := p.RunRoot(ctx, id, sandbox.Run(upload, "")); err != nil || res.ExitCode != 0 {
		t.Fatalf("run the upload: %+v, %v", res, err)
	}
	if in.Credentials[0].Injected || in.Bound[0].Headers[0].Injected {
		t.Fatal("Inject marked the caller's set")
	}
	want := map[string]map[string]string{
		"gw.paddock.test":     {"Authorization": "Bearer tok-g"},
		"models.paddock.test": {"Authorization": "Bearer tok-m"},
		"api.github.com":      {"Authorization": "Bearer ghp_real"},
		"uploads.github.com":  {"Authorization": "Bearer ghp_real"},
	}
	if got := fake.Box(id).Rules; !maps.EqualFunc(got, want, maps.Equal) {
		t.Fatalf("rules %v, want %v", got, want)
	}
	s := readSecrets(t, fake, id)
	for _, c := range s.Credentials {
		if !c.Injected {
			t.Fatalf("credential %+v not marked injected", c)
		}
		if _, _, _, err := fake.File(id, sandboxlayout.CredentialsDir+c.Audience); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the injected %s credential has a file: %v", c.Audience, err)
		}
	}
	if len(s.Credentials) != 3 || len(s.Secrets) != 1 || s.Secrets[0].Value != secretenv.Placeholder("GH_TOKEN") {
		t.Fatalf("secrets.json %+v", s)
	}
	for _, h := range s.Secrets[0].Hosts {
		if !h.Injected {
			t.Fatalf("header %+v not marked injected", h)
		}
	}
	data, _, _, _ := fake.File(id, sandbox.SecretsPath)
	for _, v := range []string{"tok-g", "tok-m", "tok-h", "ghp_real"} {
		if strings.Contains(string(data), v) || strings.Contains(string(script), v) {
			t.Fatalf("the sandbox got the value %q", v)
		}
	}
}

func TestProviderInjectRefusesSharedHosts(t *testing.T) {
	ctx := context.Background()
	fake, p := newProvider(t)
	id := create(t, p)
	for name, s := range map[string]sandbox.Secrets{
		"credentials sharing a host": {Credentials: []sandbox.Credential{
			{Audience: "gateway", Host: "paddock.test", Token: "a"}, {Audience: "models", Host: "paddock.test", Token: "b"},
		}},
		"a secret bound to a credential's host": {
			Credentials: []sandbox.Credential{{Audience: "gateway", Host: "gw.paddock.test", Token: "a"}},
			Bound: []sandbox.BoundSecret{{Name: "X", Value: "v", Headers: []sandbox.BoundHeader{
				{Host: "gw.paddock.test", Header: "Authorization", HeaderValue: "Bearer v"},
			}}},
		},
	} {
		if _, err := p.Inject(ctx, id, s); sandboxtest.Sort(err) != sandboxtest.Refused {
			t.Fatalf("%s: Inject = %v, want: %s", name, err, sandboxtest.Refused)
		}
	}
	if rules := fake.Box(id).Rules; rules != nil {
		t.Fatalf("a refused set reached the rules: %v", rules)
	}
}

func TestCheckDaemonAddr(t *testing.T) {
	if err := e2b.CheckDaemonAddr("gw.paddock.test:443"); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"gw.paddock.test:8443", "gw.paddock.test", ":443", ""} {
		if err := e2b.CheckDaemonAddr(addr); err == nil {
			t.Errorf("CheckDaemonAddr(%q) accepted", addr)
		}
	}
}
