// SPDX-License-Identifier: AGPL-3.0-only

package instabox

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/grpcws"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const (
	DefaultEndpoint = "https://api.instabox.sh"

	LeaseID  = "paddock-runtime"
	LeaseTTL = 20 * time.Minute

	unlimited = -1
)

const dataScript = `set -e
[ -d /data ] || exit 0
mountpoint -q /home/user && exit 0
if [ ! -d /data/paddock/home ]; then
  mkdir -p /data/paddock
  rm -rf /data/paddock/home.new
  cp -a /home/user /data/paddock/home.new
  mv /data/paddock/home.new /data/paddock/home
fi
grep -qs '^/data/paddock/home /home/user ' /etc/fstab ||
  echo '/data/paddock/home /home/user none bind,nofail,x-systemd.requires-mounts-for=/data 0 0' >>/etc/fstab
mount --bind /data/paddock/home /home/user`

const rebootScript = `for p in $(ps -eo pid=); do [ "$p" -ne 1 ] && [ "$p" -ne $$ ] && kill -KILL "$p" 2>/dev/null; done; true`

type Provider struct {
	Releases      *daemonrelease.Releases
	key, endpoint string
	http          sandbox.HTTP
}

var _ sandbox.Provider = (*Provider)(nil)

func NewProvider(key, endpoint string, hc *http.Client, releases *daemonrelease.Releases) *Provider {
	return &Provider{Releases: releases, key: key, endpoint: strings.TrimSuffix(cmp.Or(endpoint, DefaultEndpoint), "/"),
		http: sandbox.HTTP{Name: "instabox", Client: hc, Read: readAnswer}}
}

type machine struct {
	ID            string            `json:"id"`
	State         string            `json:"state"`
	Operation     string            `json:"operationId"`
	Metadata      map[string]string `json:"metadata"`
	MaxRunMinutes int               `json:"maxRunMinutes"`
	AutoSuspend   *int              `json:"autoSuspendAfterSeconds"`
}

func (m machine) running() bool {
	return slices.Contains([]string{"creating", "starting", "running", "resuming"}, m.State)
}

func (m machine) gone() bool { return m.State == "deleting" || m.State == "deleted" }

type operation struct {
	ID      string  `json:"id"`
	Machine string  `json:"machineId"`
	State   string  `json:"state"`
	Error   problem `json:"error"`
}

type problem struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"requestId"`
	Retryable bool   `json:"retryable"`
}

func (p problem) String() string { return p.Code + " " + p.Message + " (" + p.RequestID + ")" }

// readAnswer: only InstaBox's own 404 says that the machine is gone, and not the one about a file's missing directory.
func readAnswer(a *sandbox.Answer, _ http.Header, text []byte) {
	var body struct{ Error *problem }
	json.Unmarshal(text, &body)
	if a.Again = body.Error == nil; a.Again {
		return
	}
	a.Code, a.Message = body.Error.Code, body.Error.Message+" ("+body.Error.RequestID+")"
	a.Again = body.Error.Retryable || a.Code == "missing_parent"
}

func at(id string, rest ...string) string {
	return "/v1/machines/" + strings.Join(append([]string{url.PathEscape(id)}, rest...), "/")
}

func (p *Provider) header(more map[string]string) map[string]string {
	h := map[string]string{"X-API-Key": p.key, "User-Agent": "paddock-runtime"}
	maps.Copy(h, more)
	return h
}

func (p *Provider) call(ctx context.Context, op, method, path string, header map[string]string, in, out any) error {
	_, err := p.http.JSON(ctx, op, method, p.endpoint+path, p.header(header), in, out)
	return err
}

func once(key string) map[string]string {
	return map[string]string{"Idempotency-Key": cmp.Or(key, ids.New("op"))}
}

func (p *Provider) machine(ctx context.Context, id string) (machine, error) {
	var m machine
	err := p.call(ctx, "get", http.MethodGet, at(id), nil, nil, &m)
	if err == nil && m.gone() {
		err = fmt.Errorf("instabox get: machine %s is deleted: %w", id, sandbox.ErrNotFound)
	}
	return m, err
}

func (p *Provider) wait(ctx context.Context, op operation) (operation, error) {
	for op.State != "succeeded" && op.State != "failed" {
		err := p.call(ctx, "operation", http.MethodGet, "/v1/operations/"+url.PathEscape(op.ID)+"?wait=25s", nil, nil, &op)
		if err != nil {
			return op, err
		}
	}
	return op, nil
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// settle reads the machine once no operation runs on it, whoever began the last one and however it ended.
func (p *Provider) settle(ctx context.Context, id string) (machine, error) {
	for last := ""; ; {
		m, err := p.machine(ctx, id)
		if err != nil || m.Operation == "" {
			return m, err
		}
		if m.Operation == last {
			if err := sleep(ctx, time.Second); err != nil {
				return m, err
			}
		}
		last = m.Operation
		if _, err := p.wait(ctx, operation{ID: last}); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			return m, err
		}
	}
}

// act does one operation. When another one came first it does nothing: whoever asks looks at the machine again.
func (p *Provider) act(ctx context.Context, verb, id string) error {
	method, path, in, header := http.MethodPost, at(id, verb), any(struct{}{}), once("")
	if verb == "delete" {
		method, path, in, header["X-Confirm-Delete"] = http.MethodDelete, at(id), nil, id
	}
	var op operation
	err := p.call(ctx, verb, method, path, header, in, &op)
	if a, ok := errors.AsType[*sandbox.Answer](err); ok && a.Code == "operation_conflict" {
		return sleep(ctx, 100*time.Millisecond)
	}
	if err == nil {
		op, err = p.wait(ctx, op)
	}
	if err == nil && op.State == "failed" {
		err = fmt.Errorf("instabox %s: the operation %s failed: %s", verb, op.ID, op.Error)
	}
	return err
}

func (p *Provider) Create(ctx context.Context, req sandbox.CreateRequest) (string, error) {
	body := map[string]any{"snapshotId": req.Image, "maxRunMinutes": unlimited, "autoSuspendAfterSeconds": 0, "vault": false, "secrets": []string{}}
	if len(req.Metadata) > 0 {
		body["metadata"] = req.Metadata
	}
	var op operation
	if err := p.call(ctx, "create", http.MethodPost, "/v1/machines", once(req.Key), body, &op); err != nil {
		return "", err
	}
	if op.Machine == "" {
		return "", fmt.Errorf("instabox create: operation %s names no machine", op.ID)
	}
	m, err := p.machine(ctx, op.Machine)
	if err != nil {
		return "", err
	}
	if m.MaxRunMinutes == unlimited && (m.AutoSuspend == nil || *m.AutoSuspend == 0) {
		return m.ID, nil
	}
	suspend := "unset"
	if m.AutoSuspend != nil {
		suspend = strconv.Itoa(*m.AutoSuspend)
	}
	return "", errors.Join(fmt.Errorf("instabox create: the plan set maxRunMinutes=%d autoSuspendAfterSeconds=%s on %s; paddock needs no max run and no idle pause",
		m.MaxRunMinutes, suspend, m.ID), p.Kill(ctx, m.ID))
}

func (p *Provider) List(ctx context.Context, metadata map[string]string) ([]string, error) {
	q := url.Values{"limit": {"100"}}
	for _, k := range slices.Sorted(maps.Keys(metadata)) {
		q.Add("metadata", k+":"+metadata[k])
	}
	var ids []string
	for {
		var page struct {
			Machines   []machine `json:"machines"`
			NextCursor string    `json:"nextCursor"`
		}
		if err := p.call(ctx, "list", http.MethodGet, "/v1/machines?"+q.Encode(), nil, nil, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Machines {
			if !m.gone() && sandbox.Matches(m.Metadata, metadata) {
				ids = append(ids, m.ID)
			}
		}
		if page.NextCursor == "" || page.NextCursor == q.Get("cursor") {
			return ids, nil
		}
		q.Set("cursor", page.NextCursor)
	}
}

func (p *Provider) Resume(ctx context.Context, id string) (sandbox.Resumed, error) {
	var up sandbox.Resumed
	for {
		m, err := p.settle(ctx, id)
		if err != nil {
			return up, err
		}
		verb := "start"
		switch m.State {
		case "running":
			return up, p.ready(ctx, id)
		case "suspended":
			verb = "resume"
		}
		if err := p.act(ctx, verb, id); err != nil {
			return up, err
		}
	}
}

func (p *Provider) ready(ctx context.Context, id string) error {
	if err := p.lease(ctx, id); err != nil {
		return err
	}
	return p.script(ctx, id, "move the home onto /data", dataScript)
}

func (p *Provider) Check(ctx context.Context, id string) error { return p.Releases.Check(ctx, p, id) }

func (p *Provider) lease(ctx context.Context, id string) error {
	return p.call(ctx, "lease", http.MethodPut, at(id, "activity-leases", LeaseID), nil, map[string]any{"ttlSeconds": int(LeaseTTL.Seconds())}, nil)
}

func (p *Provider) Pause(ctx context.Context, id string) error {
	for {
		m, err := p.settle(ctx, id)
		if err != nil || !m.running() {
			return err
		}
		if err := p.call(ctx, "release", http.MethodDelete, at(id, "activity-leases", LeaseID), nil, nil, nil); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
			return err
		}
		if err := p.act(ctx, "suspend", id); err != nil {
			return err
		}
	}
}

func (p *Provider) Kill(ctx context.Context, id string) error {
	for {
		_, err := p.settle(ctx, id)
		if err == nil {
			err = p.act(ctx, "delete", id)
		}
		if errors.Is(err, sandbox.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// KeepAlive: InstaBox leases only a machine that runs.
func (p *Provider) KeepAlive(ctx context.Context, id string) (sandbox.Sandbox, error) {
	leased := p.lease(ctx, id)
	m, err := p.machine(ctx, id)
	s := sandbox.Sandbox{State: sandbox.StatePaused, Reported: m.State}
	if m.running() {
		s.State, err = sandbox.StateRunning, leased
	}
	return s, err
}

func (p *Provider) Reboot(ctx context.Context, id string) error {
	if _, err := p.Resume(ctx, id); err != nil {
		return err
	}
	return p.script(ctx, id, "reboot", rebootScript)
}

func (p *Provider) Connect(ctx context.Context, id string) (net.Conn, error) {
	type port struct {
		Port int    `json:"port"`
		URL  string `json:"url"`
	}
	var got port
	err := p.call(ctx, "publish port", http.MethodPost, at(id, "ports"), nil, map[string]any{"port": sandboxlayout.ServicePort, "name": "paddock"}, &got)
	if a, ok := errors.AsType[*sandbox.Answer](err); ok && a.Status == http.StatusConflict {
		var published struct{ Ports []port }
		err = p.call(ctx, "ports", http.MethodGet, at(id, "ports"), nil, nil, &published)
		if i := slices.IndexFunc(published.Ports, func(o port) bool { return o.Port == sandboxlayout.ServicePort }); i >= 0 {
			got = published.Ports[i]
		} else if err == nil {
			err = fmt.Errorf("instabox: port %d of %s is neither published nor publishable", sandboxlayout.ServicePort, id)
		}
	}
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(got.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return nil, fmt.Errorf("instabox: the port URL %q is not an https URL", got.URL)
	}
	return grpcws.Dialer("wss://"+u.Host+grpcws.Path, p.http.Client)(ctx, "")
}

func (p *Provider) root(ctx context.Context, id string, argv ...string) (sandbox.RunResult, error) {
	resp, err := p.http.Send(ctx, "exec", http.MethodPost, p.endpoint+at(id, "exec"), p.header(map[string]string{"Accept": "text/event-stream"}),
		map[string]any{"argv": append([]string{"sudo", "-n", "--"}, argv...), "noHistory": true})
	if err != nil {
		return sandbox.RunResult{}, err
	}
	defer resp.Body.Close()
	events := io.Reader(resp.Body)
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		events = io.MultiReader(strings.NewReader("event: exit\ndata: "), events)
	}
	res, err := readExec(events)
	if err != nil {
		return sandbox.RunResult{}, fmt.Errorf("instabox exec: %w", err)
	}
	return res, nil
}

// readExec reads the events of an exec; each has its data on one line.
func readExec(r io.Reader) (sandbox.RunResult, error) {
	var stdout, stderr sandbox.Output
	lines := bufio.NewScanner(r)
	lines.Buffer(nil, 4*sandbox.MaxOutput)
	event := ""
	for lines.Scan() {
		field, value, _ := strings.Cut(lines.Text(), ":")
		if value = strings.TrimSpace(value); field == "event" {
			event = value
		}
		if field != "data" {
			continue
		}
		var data struct {
			Data           string
			ExitCode       int
			Stdout, Stderr string
			Truncated      bool
			Error          *problem
			problem
		}
		if err := json.Unmarshal([]byte(value), &data); err != nil {
			return sandbox.RunResult{}, fmt.Errorf("decode %s: %w", event, err)
		}
		switch event {
		case "stdout":
			io.WriteString(&stdout, data.Data)
		case "stderr":
			io.WriteString(&stderr, data.Data)
		case "exit":
			io.WriteString(&stdout, data.Stdout)
			io.WriteString(&stderr, data.Stderr)
			if data.Truncated {
				return sandbox.RunResult{}, sandbox.ErrOutput
			}
			return sandbox.Result(data.ExitCode, &stdout, &stderr)
		case "error":
			return sandbox.RunResult{}, errors.New(cmp.Or(data.Error, &data.problem).String())
		}
	}
	return sandbox.RunResult{}, fmt.Errorf("the stream ended before the command did: %w", cmp.Or(lines.Err(), io.ErrUnexpectedEOF))
}

func (p *Provider) script(ctx context.Context, id, what, script string) error {
	res, err := p.root(ctx, id, "/bin/sh", "-c", script)
	if err = cmp.Or(err, res.Failed()); err != nil {
		return fmt.Errorf("instabox: %s: %w", what, err)
	}
	return nil
}

func (p *Provider) RunRoot(ctx context.Context, id, script string) (sandbox.RunResult, error) {
	return p.root(ctx, id, "/bin/bash", "-c", script)
}

// Upload: InstaBox writes a file as the sandbox user, who has passwordless sudo.
func (p *Provider) Upload(ctx context.Context, id string, data []byte) (string, error) {
	file := "/tmp/.paddock-upload." + ids.New("w")
	return file, p.call(ctx, "upload", http.MethodPut, at(id, "files")+"?"+url.Values{"path": {file}, "mode": {"0600"}}.Encode(),
		map[string]string{"Content-Type": "application/octet-stream"}, data, nil)
}

func (p *Provider) Inject(_ context.Context, _ string, s sandbox.Secrets) (sandbox.Secrets, error) {
	return s, nil
}

func (p *Provider) Close() {}
