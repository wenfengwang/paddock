// SPDX-License-Identifier: AGPL-3.0-only

package e2b

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/grpcws"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const (
	CreateKeyMetadata = "paddock_create_key"
	SystemCABundle    = "/etc/ssl/certs/ca-certificates.crt"

	StateRunning = "running"
	StatePaused  = "paused"

	CodeGuestUnresponsive = "sandbox_snapshot_guest_agent_unresponsive"

	runSeconds  = 3600
	syncTimeout = 30 * time.Second
	envdPort    = 49983
)

type Provider struct {
	Releases    *daemonrelease.Releases
	key, domain string
	http        sandbox.HTTP
	seen        sync.Map
}

var _ sandbox.Provider = (*Provider)(nil)

func NewProvider(key, domain string, hc *http.Client, releases *daemonrelease.Releases) *Provider {
	return &Provider{Releases: releases, key: key, domain: domain, http: sandbox.HTTP{Name: "e2b", Client: hc, Read: readAnswer}}
}

func CheckDaemonAddr(gateway string) error {
	if host, port, err := net.SplitHostPort(gateway); err != nil || host == "" || port != "443" {
		return fmt.Errorf("e2b: the gateway's daemon address must be host:443, got %q", gateway)
	}
	return nil
}

type box struct {
	ID           string    `json:"sandboxID"`
	State        string    `json:"state"`
	EndAt        time.Time `json:"endAt"`
	Domain       string    `json:"domain"`
	Token        string    `json:"envdAccessToken"`
	Unresponsive bool      `json:"envdUnresponsiveAtPause"`
	CPUCount     *float64  `json:"cpuCount"`
	MemoryMB     *float64  `json:"memoryMB"`
}

func (b box) sandbox() sandbox.Sandbox {
	out := sandbox.Sandbox{State: sandbox.StatePaused, Reported: b.State, VCPUs: b.CPUCount}
	if b.State == StateRunning {
		out.State, out.RunEnd = sandbox.StateRunning, b.EndAt
	}
	if b.MemoryMB != nil {
		gib := *b.MemoryMB / 1024
		out.MemoryGiB = &gib
	}
	return out
}

// readAnswer: a 404 without E2B's own code is a proxy's, and a create whose first try may have worked is worth another.
func readAnswer(a *sandbox.Answer, header http.Header, text []byte) {
	var body struct {
		Code      any    `json:"code"`
		ErrorCode string `json:"error_code"`
		Message   string `json:"message"`
	}
	json.Unmarshal(text, &body)
	code, _ := body.Code.(string)
	a.Code, a.Message = cmp.Or(body.ErrorCode, code), cmp.Or(body.Message, a.Message)
	a.Again = header.Get("Should-Retry") == "true" || body.Code == nil || strings.HasPrefix(a.Code, "idempotency_")
}

func (p *Provider) call(ctx context.Context, op, method, path, key string, in, out any) (http.Header, error) {
	return p.http.JSON(ctx, op, method, "https://api."+p.domain+path, map[string]string{"X-API-Key": p.key, "Idempotency-Key": key}, in, out)
}

func (p *Provider) act(ctx context.Context, op, method, id, rest string, in any) error {
	_, err := p.call(ctx, op, method, "/sandboxes/"+url.PathEscape(id)+rest, "", in, nil)
	return err
}

func (p *Provider) box(ctx context.Context, id string) (box, error) {
	var b box
	_, err := p.call(ctx, "get", http.MethodGet, "/sandboxes/"+url.PathEscape(id), "", nil, &b)
	if err == nil {
		p.seen.Store(id, b)
	}
	return b, err
}

func (p *Provider) connect(ctx context.Context, id string, fromDisk bool) error {
	body := map[string]any{"timeout": runSeconds}
	if fromDisk {
		body["memory"] = false
	}
	var b box
	_, err := p.call(ctx, "resume", http.MethodPost, "/v2/sandboxes/"+url.PathEscape(id)+"/connect", "", body, &b)
	if err == nil {
		p.seen.Store(id, b)
	}
	return err
}

func (p *Provider) List(ctx context.Context, metadata map[string]string) ([]string, error) {
	q := url.Values{"state": {"running,paused"}, "limit": {"100"}}
	if len(metadata) > 0 {
		want := url.Values{}
		for k, v := range metadata {
			want.Set(k, v)
		}
		q.Set("metadata", want.Encode())
	}
	var ids []string
	for {
		var page []box
		header, err := p.call(ctx, "list", http.MethodGet, "/v2/sandboxes?"+q.Encode(), "", nil, &page)
		if err != nil {
			return nil, err
		}
		for _, b := range page {
			ids = append(ids, b.ID)
		}
		next := header.Get("X-Next-Token")
		if next == "" || len(page) == 0 {
			return ids, nil
		}
		q.Set("nextToken", next)
	}
}

func (p *Provider) Create(ctx context.Context, req sandbox.CreateRequest) (string, error) {
	found, err := p.List(ctx, map[string]string{CreateKeyMetadata: req.Key})
	if err != nil {
		return "", err
	}
	if len(found) > 0 {
		return found[0], nil
	}
	metadata := map[string]string{CreateKeyMetadata: req.Key}
	maps.Copy(metadata, req.Metadata)
	var b box
	_, err = p.call(ctx, "create", http.MethodPost, "/v2/sandboxes", req.Key, map[string]any{"templateID": req.Image, "metadata": metadata,
		"timeout": runSeconds, "autoPause": true, "secure": true, "allow_internet_access": true}, &b)
	if err == nil {
		p.seen.Store(b.ID, b)
	}
	return b.ID, err
}

// KeepAlive: E2B does not find a sandbox that it paused at the end of its run.
func (p *Provider) KeepAlive(ctx context.Context, id string) (sandbox.Sandbox, error) {
	kept := p.act(ctx, "timeout", http.MethodPost, id, "/timeout", map[string]any{"timeout": runSeconds})
	if kept != nil && !errors.Is(kept, sandbox.ErrNotFound) {
		return sandbox.Sandbox{}, kept
	}
	b, err := p.box(ctx, id)
	if err == nil && kept != nil && b.State == StateRunning {
		err = fmt.Errorf("%v, while the sandbox runs", kept)
	}
	return b.sandbox(), err
}

func (p *Provider) Resume(ctx context.Context, id string) (sandbox.Resumed, error) {
	b, err := p.box(ctx, id)
	if err != nil {
		return sandbox.Resumed{}, err
	}
	s := b.sandbox()
	out := sandbox.Resumed{VCPUs: s.VCPUs, MemoryGiB: s.MemoryGiB}
	for _, v := range sandboxlayout.CAVariables {
		out.Env = append(out.Env, v+"="+SystemCABundle)
	}
	fromDisk := b.State == StatePaused && b.Unresponsive
	if !fromDisk {
		err = p.connect(ctx, id, false)
		a, ok := errors.AsType[*sandbox.Answer](err)
		fromDisk = ok && a.Code == CodeGuestUnresponsive
	}
	if fromDisk {
		err = p.connect(ctx, id, true)
	}
	return out, err
}

func (p *Provider) Check(ctx context.Context, id string) error { return p.Releases.Check(ctx, p, id) }

func (p *Provider) Pause(ctx context.Context, id string) error {
	sctx, cancel := context.WithTimeout(ctx, syncTimeout)
	p.run(sctx, id, "sync")
	cancel()
	err := p.act(ctx, "pause", http.MethodPost, id, "/pause", nil)
	if a, ok := errors.AsType[*sandbox.Answer](err); !ok || a.Status != http.StatusConflict {
		return err
	}
	b, gerr := p.box(ctx, id)
	if gerr != nil || b.State == StatePaused {
		return gerr
	}
	return err
}

func (p *Provider) Reboot(ctx context.Context, id string) error {
	if err := p.Pause(ctx, id); err != nil {
		return err
	}
	return p.connect(ctx, id, true)
}

func (p *Provider) Kill(ctx context.Context, id string) error {
	p.seen.Delete(id)
	if err := p.act(ctx, "kill", http.MethodDelete, id, "", nil); !errors.Is(err, sandbox.ErrNotFound) {
		return err
	}
	return nil
}

func (p *Provider) Connect(ctx context.Context, id string) (net.Conn, error) {
	host, _, err := p.reach(ctx, id, sandboxlayout.ServicePort)
	if err != nil {
		return nil, err
	}
	c, err := grpcws.Dialer("wss://"+host+grpcws.Path, p.http.Client)(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("e2b connect: %w", err)
	}
	return c, nil
}

func (p *Provider) reach(ctx context.Context, id string, port int) (host, token string, err error) {
	b, ok := p.seen.Load(id)
	if !ok {
		if b, err = p.box(ctx, id); err != nil {
			return "", "", err
		}
	}
	return fmt.Sprintf("%d-%s.%s", port, id, cmp.Or(b.(box).Domain, p.domain)), b.(box).Token, nil
}

// envd is E2B's own agent in the sandbox. What it refuses says nothing about the sandbox, or about our key.
func (p *Provider) envd(ctx context.Context, op, id, path string, header map[string]string, body []byte) (*http.Response, error) {
	host, token, err := p.reach(ctx, id, envdPort)
	if err != nil {
		return nil, err
	}
	header["E2b-Sandbox-Id"], header["E2b-Sandbox-Port"] = id, strconv.Itoa(envdPort)
	header["Authorization"], header["X-Access-Token"] = "Basic "+base64.StdEncoding.EncodeToString([]byte("root:")), token
	resp, err := p.http.Send(ctx, op, http.MethodPost, "https://"+host+path, header, body)
	if a, ok := errors.AsType[*sandbox.Answer](err); ok {
		err = a
	}
	return resp, err
}

func (p *Provider) run(ctx context.Context, id string, argv ...string) (sandbox.RunResult, error) {
	const op = "process.Process/Start"
	msg, err := json.Marshal(map[string]any{"process": map[string]any{"cmd": argv[0], "args": argv[1:]}})
	if err != nil {
		return sandbox.RunResult{}, fmt.Errorf("e2b %s: %w", op, err)
	}
	resp, err := p.envd(ctx, op, id, "/"+op, map[string]string{"Content-Type": "application/connect+json", "Connect-Protocol-Version": "1"},
		append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg))), msg...))
	if err != nil {
		return sandbox.RunResult{}, err
	}
	defer resp.Body.Close()
	res, err := readProcess(resp.Body)
	if err != nil {
		return sandbox.RunResult{}, fmt.Errorf("e2b %s: %w", op, err)
	}
	return res, nil
}

// readProcess reads Connect's stream: each message has five bytes before it, flags and length.
func readProcess(r io.Reader) (sandbox.RunResult, error) {
	var stdout, stderr sandbox.Output
	for {
		var head [5]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return sandbox.RunResult{}, fmt.Errorf("the stream ended before the process did: %w", err)
		}
		size := binary.BigEndian.Uint32(head[1:])
		if size > 2*sandbox.MaxOutput {
			return sandbox.RunResult{}, sandbox.ErrOutput
		}
		msg := make([]byte, size)
		if _, err := io.ReadFull(r, msg); err != nil {
			return sandbox.RunResult{}, err
		}
		var m struct {
			Event struct {
				Data struct{ Stdout, Stderr []byte }
				End  *struct{ ExitCode int }
			}
			Error struct{ Code, Message string }
		}
		if err := json.Unmarshal(msg, &m); err != nil {
			return sandbox.RunResult{}, err
		}
		if head[0]&2 != 0 {
			return sandbox.RunResult{}, fmt.Errorf("the stream ended before the process did: %s %s", m.Error.Code, m.Error.Message)
		}
		stdout.Write(m.Event.Data.Stdout)
		stderr.Write(m.Event.Data.Stderr)
		if m.Event.End != nil {
			return sandbox.Result(m.Event.End.ExitCode, &stdout, &stderr)
		}
	}
}

func (p *Provider) RunRoot(ctx context.Context, id, script string) (sandbox.RunResult, error) {
	return p.run(ctx, id, "/bin/bash", "-c", script)
}

// Upload puts the file where only root can enter: envd writes it readable for everybody.
func (p *Provider) Upload(ctx context.Context, id string, data []byte) (string, error) {
	file := sandbox.UploadPath()
	res, err := p.RunRoot(ctx, id, `install -d -m 0700 "`+sandbox.ScriptRoot+path.Dir(file)+`"`)
	if err = cmp.Or(err, res.Failed()); err != nil {
		return "", fmt.Errorf("make %s: %w", path.Dir(file), err)
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, _ := form.CreateFormFile("file", file)
	part.Write(data)
	form.Close()
	resp, err := p.envd(ctx, "files.write", id, "/files?"+url.Values{"path": {file}, "username": {"root"}}.Encode(),
		map[string]string{"Content-Type": form.FormDataContentType()}, body.Bytes())
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	return file, nil
}

func (p *Provider) Inject(ctx context.Context, id string, in sandbox.Secrets) (sandbox.Secrets, error) {
	s := sandbox.Secrets{Credentials: slices.Clone(in.Credentials), Bound: slices.Clone(in.Bound)}
	rules := map[string]map[string]string{}
	owner := map[string]string{}
	for i, c := range s.Credentials {
		s.Credentials[i].Injected = true
		if c.Host == "" {
			continue
		}
		if have, ok := owner[c.Host]; ok {
			return s, &sandbox.Refused{Reason: fmt.Sprintf("the %s and %s credentials share the host %s; each needs a host of its own", have, c.Audience, c.Host)}
		}
		owner[c.Host] = c.Audience
		rules[c.Host] = map[string]string{"Authorization": "Bearer " + c.Token}
	}
	for i, b := range s.Bound {
		s.Bound[i].Headers = slices.Clone(b.Headers)
		for j, h := range b.Headers {
			if aud, ok := owner[h.Host]; ok {
				return s, &sandbox.Refused{Reason: fmt.Sprintf("the secret %s is bound to %s, the host of the %s credential", b.Name, h.Host, aud)}
			}
			if rules[h.Host] == nil {
				rules[h.Host] = map[string]string{}
			}
			rules[h.Host][h.Header] = h.HeaderValue
			s.Bound[i].Headers[j].Injected = true
		}
	}
	network := map[string]any{}
	for host, headers := range rules {
		network[host] = []any{map[string]any{"transform": map[string]any{"headers": headers}}}
	}
	return s, p.act(ctx, "network", http.MethodPut, id, "/network", map[string]any{"rules": network, "allow_internet_access": true})
}

func (p *Provider) Close() {}
