// SPDX-License-Identifier: AGPL-3.0-only

package ssh

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const (
	RecordPath = "/etc/paddock/sandbox.json"
	Image      = "setup-machine"

	keepaliveInterval = 30 * time.Second
	keepaliveTimeout  = 15 * time.Second
)

var handshakeTimeout = 30 * time.Second

var SandboxAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(sandboxlayout.ServicePort))

const stopUserScript = `(for i in $(seq 50); do pkill -KILL -u ` + sandboxlayout.User + ` || exit 0; sleep 0.1; done; exit 1)`

const stopScript = daemonrelease.StopScript + " && " + stopUserScript

const record = sandbox.ScriptRoot + RecordPath

const stateScript = `l="` + sandbox.ScriptRoot + sandboxlayout.SupervisorLock + `"
if [ -e "$l" ] && ! flock -n -s "$l" true; then echo running; else echo paused; fi`

const uploadScript = `f="` + sandbox.ScriptRoot + `$1"; install -d -m 0700 -- "${f%/*}" && umask 077 && cat >"$f"`

const (
	exitNoRecord = 3
	noRecord     = "paddock: the machine records no such sandbox"
)

var clearScript = func() string {
	s := "rm -rf --"
	for _, f := range []string{sandboxlayout.DaemonEnv, sandboxlayout.RuntimeKeys, sandbox.SecretsPath, strings.TrimSuffix(sandboxlayout.CredentialsDir, "/")} {
		s += ` "` + sandbox.ScriptRoot + f + `"`
	}
	return s
}()

var createScript = `set -e
f="` + record + `"
if [ ! -e "$f" ]; then
	{ ` + stopScript + `; } || exit 1
	v="` + sandbox.ScriptRoot + sandboxlayout.StateDir + `"
	mkdir -p "$v"
	find "$v" -mindepth 1 -delete
	mkdir -p "` + sandbox.ScriptRoot + sandboxlayout.LogDir + `" "` + sandbox.ScriptRoot + sandboxlayout.RunDir + `"
	` + clearScript + `
	mkdir -p "$(dirname "$f")"
	t="$(mktemp "$f.XXXXXX")"
	printf '%s' "$1" >"$t"
	chmod 644 "$t"
	ln "$t" "$f" 2>/dev/null || true
	rm -f "$t"
fi
cat "$f"`

var errHostKey = &sandbox.Refused{Field: "hostKey", Reason: "the machine shows another host key than the configured one"}

type Config struct {
	Host       string
	Port       int
	User       string
	PrivateKey string
	HostKey    string
}

type Dial func(ctx context.Context, network, addr string) (net.Conn, error)

// Provider is a machine that holds one sandbox. Its first call logs in, and the connection stays until Close.
type Provider struct {
	addr     string
	login    *gossh.ClientConfig
	dial     Dial
	releases *daemonrelease.Releases

	mu     sync.Mutex
	client *gossh.Client
}

var _ sandbox.Provider = (*Provider)(nil)

func New(c Config, releases *daemonrelease.Releases, dial Dial) (*Provider, error) {
	key, err := gossh.ParsePrivateKey([]byte(c.PrivateKey))
	if err != nil {
		return nil, fmt.Errorf("ssh: privateKey: %w", err)
	}
	hostKey, _, _, _, err := gossh.ParseAuthorizedKey([]byte(c.HostKey))
	if err != nil {
		return nil, fmt.Errorf("ssh: hostKey: %w", err)
	}
	login := &gossh.ClientConfig{User: c.User, Auth: []gossh.AuthMethod{gossh.PublicKeys(key)}, HostKeyAlgorithms: []string{hostKey.Type()},
		HostKeyCallback: func(_ string, _ net.Addr, got gossh.PublicKey) error {
			if !bytes.Equal(got.Marshal(), hostKey.Marshal()) {
				return errHostKey
			}
			return nil
		}}
	if hostKey.Type() == gossh.KeyAlgoRSA {
		login.HostKeyAlgorithms = []string{gossh.KeyAlgoRSASHA512, gossh.KeyAlgoRSASHA256}
	}
	return &Provider{addr: net.JoinHostPort(c.Host, strconv.Itoa(cmp.Or(c.Port, 22))), login: login, dial: dial, releases: releases}, nil
}

func (p *Provider) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		p.client.Close()
		p.client = nil
	}
}

func (p *Provider) connection(ctx context.Context) (*gossh.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		return p.client, nil
	}
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	nc, err := p.dial(ctx, "tcp", p.addr)
	if err != nil {
		return nil, fmt.Errorf("ssh: dial %s: %w", p.addr, err)
	}
	defer context.AfterFunc(ctx, func() { nc.Close() })()
	conn, channels, requests, err := gossh.NewClientConn(nc, p.addr, p.login)
	if err != nil {
		nc.Close()
		if negotiation, ok := errors.AsType[*gossh.AlgorithmNegotiationError](err); ok && negotiation.What == "host key" {
			err = errHostKey
		}
		return nil, fmt.Errorf("ssh: connect to %s: %w", p.addr, cmp.Or(ctx.Err(), err))
	}
	p.client = gossh.NewClient(conn, channels, requests)
	go watch(p.client)
	return p.client, nil
}

// watch closes the connection of a machine that no longer answers.
func watch(client *gossh.Client) {
	defer client.Close()
	for {
		time.Sleep(keepaliveInterval)
		late := time.AfterFunc(keepaliveTimeout, func() { client.Close() })
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		late.Stop()
		if err != nil {
			return
		}
	}
}

// root runs a script as root. A context that ends takes the connection with it, and so does every error but the script's.
func (p *Provider) root(ctx context.Context, script string, stdin io.Reader, args ...string) (sandbox.RunResult, error) {
	command := "/bin/bash -c " + sandbox.Quote(script) + " paddock"
	for _, a := range args {
		command += " " + sandbox.Quote(a)
	}
	if p.login.User != "root" {
		command = "sudo -n -- " + command
	}
	client, err := p.connection(ctx)
	if err != nil {
		return sandbox.RunResult{}, err
	}
	defer context.AfterFunc(ctx, p.Close)()
	var stdout, stderr sandbox.Output
	session, err := client.NewSession()
	if err == nil {
		defer session.Close()
		session.Stdin, session.Stdout, session.Stderr = stdin, &stdout, &stderr
		err = session.Run(command)
	}
	code := 0
	if exit, ok := errors.AsType[*gossh.ExitError](err); ok {
		code = max(1, exit.ExitStatus())
	} else if err != nil {
		p.Close()
		return sandbox.RunResult{}, fmt.Errorf("ssh: run on %s: %w", p.addr, cmp.Or(ctx.Err(), err))
	}
	return sandbox.Result(code, &stdout, &stderr)
}

func (p *Provider) Probe(ctx context.Context) error {
	res, err := p.root(ctx, `[ -x "`+sandbox.ScriptRoot+sandboxlayout.CurrentBinary+`" ]`, nil)
	switch {
	case err != nil && strings.Contains(err.Error(), "unable to authenticate"):
		return &sandbox.Refused{Field: "privateKey", Reason: "the machine refuses the login of this account with this key", Err: err}
	case err == nil && res.ExitCode != 0:
		return &sandbox.Refused{Field: "host", Err: fmt.Errorf("ssh: probe %s: %w", p.addr, res.Failed()),
			Reason: sandboxlayout.CurrentBinary + " is not an executable that sudo -n reaches as root on the machine; run deploy/ssh/setup-machine.sh on it"}
	}
	return err
}

var validID = regexp.MustCompile(`^ssh-[0-9a-f]{32}$`)

// on runs a script for the sandbox that the machine records.
func (p *Provider) on(ctx context.Context, id, script string, stdin io.Reader, args ...string) (sandbox.RunResult, error) {
	gone := fmt.Errorf("ssh: %s: %w", id, sandbox.ErrNotFound)
	if !validID.MatchString(id) {
		return sandbox.RunResult{}, gone
	}
	guard := fmt.Sprintf(`grep -qsF '"id":"%s"' "%s" || { echo '%s' >&2; exit %d; }`+"\n", id, record, noRecord, exitNoRecord)
	res, err := p.root(ctx, guard+script, stdin, args...)
	if res.ExitCode == exitNoRecord && strings.HasSuffix(strings.TrimSpace(res.Stderr), noRecord) {
		err = gone
	}
	return res, err
}

func (p *Provider) do(ctx context.Context, id, script string) (string, error) {
	res, err := p.on(ctx, id, script, nil)
	return res.Stdout, cmp.Or(err, res.Failed())
}

type recorded struct {
	ID       string            `json:"id"`
	Metadata map[string]string `json:"metadata"`
}

func (p *Provider) read(ctx context.Context, script string, args ...string) (recorded, error) {
	var r recorded
	res, err := p.root(ctx, script, nil, args...)
	if err = cmp.Or(err, res.Failed()); err == nil && res.Stdout != "" {
		err = json.Unmarshal([]byte(res.Stdout), &r)
	}
	if err != nil {
		return r, fmt.Errorf("ssh: read %s: %w", RecordPath, err)
	}
	return r, nil
}

func (p *Provider) Create(ctx context.Context, req sandbox.CreateRequest) (string, error) {
	key := sha256.Sum256([]byte(req.Key))
	id := "ssh-" + hex.EncodeToString(key[:16])
	data, err := json.Marshal(recorded{ID: id, Metadata: req.Metadata})
	if err != nil {
		return "", fmt.Errorf("ssh create: %w", err)
	}
	r, err := p.read(ctx, createScript, string(data))
	if err == nil && r.ID != id {
		err = &sandbox.Refused{Reason: "the machine holds the sandbox " + r.ID}
	}
	return id, err
}

func (p *Provider) List(ctx context.Context, metadata map[string]string) ([]string, error) {
	r, err := p.read(ctx, `[ ! -e "`+record+`" ] || cat "`+record+`"`)
	if err != nil || r.ID == "" || !sandbox.Matches(r.Metadata, metadata) {
		return nil, err
	}
	return []string{r.ID}, nil
}

func (p *Provider) KeepAlive(ctx context.Context, id string) (sandbox.Sandbox, error) {
	state, err := p.do(ctx, id, stateScript)
	state = strings.TrimSpace(state)
	return sandbox.Sandbox{State: sandbox.State(state), Reported: state}, err
}

func (p *Provider) Resume(ctx context.Context, id string) (sandbox.Resumed, error) {
	_, err := p.do(ctx, id, "true")
	return sandbox.Resumed{Env: []string{sandboxlayout.ServiceAddrEnv + "=" + SandboxAddr}}, err
}

func (p *Provider) Check(ctx context.Context, id string) error { return p.releases.Check(ctx, p, id) }

func (p *Provider) Pause(ctx context.Context, id string) error {
	_, err := p.do(ctx, id, stopScript)
	return err
}

func (p *Provider) Reboot(ctx context.Context, id string) error { return p.Pause(ctx, id) }

func (p *Provider) Kill(ctx context.Context, id string) error {
	_, err := p.do(ctx, id, "{ "+stopScript+"; } && "+clearScript+` && rm -f "`+record+`"`)
	if errors.Is(err, sandbox.ErrNotFound) {
		return nil
	}
	return err
}

func (p *Provider) RunRoot(ctx context.Context, id, script string) (sandbox.RunResult, error) {
	return p.on(ctx, id, script, nil)
}

func (p *Provider) Upload(ctx context.Context, id string, data []byte) (string, error) {
	file := sandbox.UploadPath()
	res, err := p.on(ctx, id, uploadScript, bytes.NewReader(data), file)
	return file, cmp.Or(err, res.Failed())
}

func (p *Provider) Inject(_ context.Context, _ string, s sandbox.Secrets) (sandbox.Secrets, error) {
	return s, nil
}

func (p *Provider) Connect(ctx context.Context, id string) (net.Conn, error) {
	if _, err := p.do(ctx, id, "true"); err != nil {
		return nil, err
	}
	client, err := p.connection(ctx)
	if err != nil {
		return nil, err
	}
	nc, err := client.DialContext(ctx, "tcp", SandboxAddr)
	if err != nil {
		return nil, fmt.Errorf("ssh: dial %s on %s: %w", SandboxAddr, p.addr, err)
	}
	return nc, nil
}
