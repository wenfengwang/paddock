// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/netcause/leaktest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox/instaboxfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/netguard"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh/sshtest"
)

type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	res := rec.Result()
	res.Request = r
	return res, nil
}

type checkKit struct {
	e2b  *e2bfake.Fake
	ib   *instaboxfake.Fake
	ssh  *sshtest.Server
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

func newCheckKit(t *testing.T) *checkKit {
	k := &checkKit{e2b: e2bfake.New(), ib: instaboxfake.New(), ssh: sshtest.Start(t)}
	t.Cleanup(k.e2b.Close)
	t.Cleanup(k.ib.Close)
	k.e2b.APIKey = "e2b-key"
	k.ssh.InstallDaemon(t)
	k.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, k.ssh.Addr)
	}
	return k
}

var checkDaemons = Daemons{ReleasesURL: releasefake.Base, GatewayAddr: "gateway.example.com:443", ModelEndpoint: "https://models.example.com"}

func (k *checkKit) providers(d Daemons) *Providers {
	mux := http.NewServeMux()
	mux.Handle("/v2/", k.e2b)
	mux.Handle("/v1/", k.ib)
	return NewProvidersOn(d, Network{Vendors: &http.Client{Transport: handlerTransport{mux}}, Releases: releasefake.Client(), Dial: k.dial})
}

func (k *checkKit) sshConfig(t *testing.T, edit func(map[string]any)) string {
	c := map[string]any{"host": "machine.example.com", "user": "root", "privateKey": k.ssh.UserKey(), "hostKey": k.ssh.AuthorizedHostKey()}
	if edit != nil {
		edit(c)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const (
	e2bConfig      = `{"apiKey":"e2b-key","image":"tpl"}`
	instaboxConfig = `{"apiKey":"` + instaboxfake.Key + `","image":"snap"}`
)

func wantField(t *testing.T, err error, field string) {
	t.Helper()
	f, ok := errors.AsType[*sandbox.Refused](err)
	if !ok || f.Field != field || !strings.Contains(f.Reason, strings.TrimPrefix(field, "config.")) {
		t.Fatalf("got %v, want a fault of %s naming it", err, field)
	}
}

func wantCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if st, ok := status.FromError(err); !ok || st.Code() != code {
		t.Fatalf("got %v, want %v", err, code)
	}
}

func TestCheckPassesOnEveryKind(t *testing.T) {
	k := newCheckKit(t)
	p := k.providers(checkDaemons)
	for kind, config := range map[string]string{"e2b": e2bConfig, "instabox": instaboxConfig, "ssh": k.sshConfig(t, nil)} {
		if err := p.Check(context.Background(), kind, config); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
}

func TestCheckTheDeployment(t *testing.T) {
	k := newCheckKit(t)
	with := func(edit func(*Daemons)) *Providers {
		d := checkDaemons
		edit(&d)
		return k.providers(d)
	}
	for _, tc := range []struct {
		kind  string
		edit  func(*Daemons)
		field string
	}{
		{"instabox", func(d *Daemons) { d.GatewayAddr = "127.0.0.1:9443" }, keyGatewayAddr},
		{"instabox", func(d *Daemons) { d.GatewayAddr = "localhost:9443" }, keyGatewayAddr},
		{"ssh", func(d *Daemons) { d.GatewayAddr = "[::1]:9443" }, keyGatewayAddr},
		{"ssh", func(d *Daemons) { d.GatewayAddr = "" }, keyGatewayAddr},
		{"instabox", func(d *Daemons) { d.ModelEndpoint = "http://127.0.0.1:8080/models" }, keyModelEndpoint},
		{"instabox", func(d *Daemons) { d.ModelEndpoint = "" }, keyModelEndpoint},
		{"e2b", func(d *Daemons) { d.GatewayAddr = "gateway.example.com:9443" }, keyGatewayAddr},
		{"instabox", func(d *Daemons) { d.ReleasesURL = "" }, keyReleasesURL},
	} {
		config := instaboxConfig
		switch tc.kind {
		case "e2b":
			config = e2bConfig
		case "ssh":
			config = k.sshConfig(t, nil)
		}
		wantField(t, with(tc.edit).Check(context.Background(), tc.kind, config), tc.field)
	}
	if len(k.ib.Requests()) != 0 || len(k.ssh.Ran()) != 0 {
		t.Fatalf("a deployment fault reached the backend: %v %v", k.ib.Requests(), k.ssh.Ran())
	}
}

func TestCheckTheBackend(t *testing.T) {
	k := newCheckKit(t)
	p := k.providers(checkDaemons)
	ctx := context.Background()
	wantField(t, p.Check(ctx, "e2b", `{"apiKey":"other","image":"tpl"}`), "config.apiKey")
	wantField(t, p.Check(ctx, "instabox", `{"apiKey":"other","image":"snap"}`), "config.apiKey")
	wantField(t, p.Check(ctx, "e2b", `{"apiKey":"k","image":1}`), "config")

	pinned := k.sshConfig(t, nil)
	other, _ := sshtest.NewKey(t)
	k.ssh.SetHostKey(other)
	wantField(t, p.Check(ctx, "ssh", pinned), "config.hostKey")
	_, stranger := sshtest.NewKey(t)
	wantField(t, p.Check(ctx, "ssh", k.sshConfig(t, func(c map[string]any) { c["privateKey"] = string(stranger) })), "config.privateKey")
	k.ssh.SetEnv("PADDOCK_ROOT=" + t.TempDir())
	wantField(t, p.Check(ctx, "ssh", k.sshConfig(t, nil)), "config.host")
	for _, cmd := range k.ssh.Ran() {
		if !strings.Contains(cmd, "-x") || strings.Contains(cmd, "mkdir") || strings.Contains(cmd, "rm ") || strings.Contains(cmd, "sandbox.json") {
			t.Fatalf("the check ran more than a look: %q", cmd)
		}
	}

	k.ib.Fail = func(*http.Request) *sandbox.Answer {
		return &sandbox.Answer{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "down"}
	}
	wantCode(t, p.Check(ctx, "instabox", instaboxConfig), codes.FailedPrecondition)

	closed := porttest.Addr(t)
	k.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, closed)
	}
	wantCode(t, k.providers(checkDaemons).Check(ctx, "ssh", k.sshConfig(t, nil)), codes.FailedPrecondition)
}

func TestCheckGivesUpInTime(t *testing.T) {
	k := newCheckKit(t)
	defer func(d time.Duration) { checkTimeout = d }(checkTimeout)
	checkTimeout = 200 * time.Millisecond
	hang := make(chan struct{})
	defer close(hang)
	k.ib.Fail = func(r *http.Request) *sandbox.Answer {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
		return &sandbox.Answer{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "down"}
	}
	start := time.Now()
	wantCode(t, k.providers(checkDaemons).Check(context.Background(), "instabox", instaboxConfig), codes.FailedPrecondition)
	if d := time.Since(start); d > time.Minute {
		t.Fatalf("the check took %v", d)
	}
}

func TestCheckBlockedNamesOnlyWhatTheCallerSupplied(t *testing.T) {
	k := newCheckKit(t)
	g := netguard.New(nil)
	metadata := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return g.DialContext(ctx, network, "169.254.169.254:80")
	}
	p := NewProvidersOn(checkDaemons, Network{Vendors: &http.Client{Transport: &http.Transport{DialContext: metadata}}, Releases: releasefake.Client(), Dial: metadata})
	ctx := context.Background()
	for _, c := range []struct{ kind, config, field string }{
		{"e2b", `{"apiKey":"e2b-key","image":"tpl","domain":"e2b.example.com"}`, "config.domain"},
		{"instabox", `{"apiKey":"k","image":"snap","endpoint":"https://ib.example.com:8443"}`, "config.endpoint"},
		{"ssh", k.sshConfig(t, nil), "config.host"},
	} {
		err := p.Check(ctx, c.kind, c.config)
		wantField(t, err, c.field)
		if want := c.field + ": the deployment blocks connections to this address"; err.Error() != want {
			t.Fatalf("%s: got %v, want %q", c.kind, err, want)
		}
		leaktest.NoForeignAddresses(t, err.Error())
	}
}

func TestCheckBlockedAddresses(t *testing.T) {
	k := newCheckKit(t)
	host, port := k.ssh.Endpoint()
	guarded := NewProviders(checkDaemons, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")})
	p := NewProvidersOn(checkDaemons, Network{Vendors: guarded.net.Vendors, Releases: releasefake.Client(), Dial: guarded.net.Dial})
	wantField(t, p.Check(context.Background(), "ssh", k.sshConfig(t, func(c map[string]any) { c["host"], c["port"] = host, port })), "config.host")
	if len(k.ssh.Ran()) != 0 {
		t.Fatalf("a blocked machine was reached: %v", k.ssh.Ran())
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckARefusingServer(t *testing.T) {
	k := newCheckKit(t)
	ctx := context.Background()
	k.ib.Fail = func(*http.Request) *sandbox.Answer {
		return &sandbox.Answer{Status: http.StatusNotFound, Code: "not_found", Message: "no route"}
	}
	wantField(t, k.providers(checkDaemons).Check(ctx, "instabox", instaboxConfig), "config.endpoint")
	k.ib.Fail = func(*http.Request) *sandbox.Answer {
		return &sandbox.Answer{Status: http.StatusTooManyRequests, Code: "rate_limited", Message: "slow down"}
	}
	wantCode(t, k.providers(checkDaemons).Check(ctx, "instabox", instaboxConfig), codes.FailedPrecondition)
}

func wantMessage(t *testing.T, err error, want string) {
	t.Helper()
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.FailedPrecondition || st.Message() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
	leaktest.NoForeignAddresses(t, st.Message())
}

func TestCheckNamesOnlyWhatTheCallerSupplied(t *testing.T) {
	defer func(d time.Duration) { checkTimeout = d }(checkTimeout)
	checkTimeout = 3 * time.Second
	ctx := context.Background()
	peer := &net.TCPAddr{IP: net.ParseIP("10.0.0.7"), Port: 22}
	dns := func(name string) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: name, Server: "10.96.0.10:53", IsNotFound: true}}
	}
	for _, c := range []struct {
		err  error
		want string
	}{
		{dns("machine.example.com"), "host not found"},
		{&net.OpError{Op: "dial", Net: "tcp", Addr: peer, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, "connection refused"},
		{&net.OpError{Op: "dial", Net: "tcp", Addr: peer, Err: os.ErrDeadlineExceeded}, "did not answer"},
		{errors.New("dial tcp 10.0.0.7:22 through [fd00::7]:1080: odd"), "connection failed"},
	} {
		k := newCheckKit(t)
		k.dial = func(context.Context, string, string) (net.Conn, error) { return nil, c.err }
		wantMessage(t, k.providers(checkDaemons).Check(ctx, "ssh", k.sshConfig(t, func(m map[string]any) { m["port"] = 2222 })),
			"config.host: "+c.want)
	}

	k := newCheckKit(t)
	resolver := roundTrip(func(r *http.Request) (*http.Response, error) { return nil, dns(r.URL.Hostname()) })
	vendors := NewProvidersOn(checkDaemons, Network{Vendors: &http.Client{Transport: resolver}, Releases: releasefake.Client(), Dial: k.dial})
	wantMessage(t, vendors.Check(ctx, "e2b", `{"apiKey":"e2b-key","image":"tpl","domain":"e2b.example.com"}`),
		"config.domain: host not found")
	wantMessage(t, vendors.Check(ctx, "instabox", `{"apiKey":"k","image":"snap","endpoint":"https://ib.example.com:8443"}`),
		"config.endpoint: host not found")

	k.ib.Fail = func(*http.Request) *sandbox.Answer {
		return &sandbox.Answer{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "down at 10.0.0.8"}
	}
	wantMessage(t, k.providers(checkDaemons).Check(ctx, "instabox", instaboxConfig), "config.endpoint: the sandbox provider answered 503")
}

func deploymentList(t *testing.T, providers string) []config.SandboxProvider {
	t.Helper()
	f, ps := config.Parse([]byte(`
deployment: { name: test }
database: { url: postgres://db/paddock }
keys: { runtime: [`+seed+`] }
gateway: { public_addr: "gateway.example.com:443" }
runtime: { daemon_releases_url: "`+releasefake.Base+`" }
models: { public_url: https://models.example.com }
sandbox:
  providers:
`+providers), config.RoleRuntime)
	if len(ps) > 0 {
		t.Fatal(ps)
	}
	return f.Sandbox.Providers
}

func TestDeployment(t *testing.T) {
	k := newCheckKit(t)
	ctx := context.Background()
	list := deploymentList(t, `
    - { name: main, kind: e2b, default: true, api_key: e2b-key, image: tpl }
    - { name: boxes, kind: instabox, api_key: `+instaboxfake.Key+`, image: snap, idle_sleep_seconds: 1800 }
`)
	p := k.providers(checkDaemons)
	got, warnings, err := p.deployed(ctx, list)
	if err != nil || len(warnings) != 0 || len(got) != 2 {
		t.Fatalf("deployed = %v, %v, %v", got, warnings, err)
	}
	for name, want := range map[string]lifecycle.Opened{
		"main":  {Kind: "e2b", BaseImage: "tpl", IdleSleep: 10 * time.Minute},
		"boxes": {Kind: "instabox", BaseImage: "snap", IdleSleep: 30 * time.Minute},
	} {
		in, err := p.Open(got[name].Kind, got[name].Config)
		if err != nil || in.Kind != want.Kind || in.BaseImage != want.BaseImage || in.IdleSleep != want.IdleSleep || in.Provider == nil {
			t.Fatalf("%s = %+v, %v", name, in, err)
		}
	}

	if got, warnings, err := p.deployed(ctx, nil); err != nil || len(got) != 0 || len(warnings) != 0 {
		t.Fatalf("no instance: %v, %v, %v", got, warnings, err)
	}

	refused := deploymentList(t, `
    - { name: main, kind: e2b, default: true, api_key: wrong-key, image: tpl }
`)
	got, warnings, err = p.deployed(ctx, refused)
	if err != nil || len(got) != 1 || len(warnings) != 1 || !strings.HasPrefix(warnings[0], "sandbox.providers[0] (main): ") || !strings.Contains(warnings[0], "config.apiKey") {
		t.Fatalf("a refused key is a warning: %v, %v, %v", got, warnings, err)
	}

	for _, tc := range []struct {
		edit func(*Daemons)
		key  string
	}{
		{func(d *Daemons) { d.GatewayAddr = "127.0.0.1:9443" }, keyGatewayAddr},
		{func(d *Daemons) { d.ModelEndpoint = "http://127.0.0.1:8080/models" }, keyModelEndpoint},
		{func(d *Daemons) { d.ReleasesURL = "" }, keyReleasesURL},
	} {
		d := checkDaemons
		tc.edit(&d)
		got, _, err := k.providers(d).deployed(ctx, list)
		if err == nil || len(got) != 0 {
			t.Fatalf("%s: the start was not stopped: %v", tc.key, got)
		}
		for _, path := range []string{"sandbox.providers[0]: ", "sandbox.providers[1]: "} {
			if !strings.Contains(err.Error(), path) {
				t.Fatalf("%s: %v does not name %s", tc.key, err, path)
			}
		}
		wantField(t, errors.Unwrap(err.(interface{ Unwrap() []error }).Unwrap()[0]), tc.key)
	}

	local := []config.SandboxProvider{{Name: "here", Kind: config.SandboxLocal}}
	if _, _, err := p.deployed(ctx, local); err == nil || !strings.Contains(err.Error(), `no deployment instance of kind "local"`) {
		t.Fatalf("a local instance in a hosted runtime: %v", err)
	}
}
