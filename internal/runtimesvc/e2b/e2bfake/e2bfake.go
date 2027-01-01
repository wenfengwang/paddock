// SPDX-License-Identifier: AGPL-3.0-only

package e2bfake

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/grpcws"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

type Box struct {
	ID        string
	Template  string
	State     string
	Metadata  map[string]string
	Timeout   time.Duration
	AutoPause bool
	Files     map[string][]byte
	Dirs      map[string]bool
	Created   time.Time
	StartedAt time.Time
	EndAt     time.Time

	GuestUnresponsive bool
	Rules             map[string]map[string]string

	root   string
	owners map[string]string
	snap   *execution
}

type execution struct {
	root             string
	owners           map[string]string
	startedAt, endAt time.Time
}

type Fake struct {
	mu       sync.Mutex
	boxes    map[string]*Box
	n        int
	calls    []string
	keys     map[string]string
	attempts []string

	dir      string
	services map[string]string
	api      *http.ServeMux
	envd     *http.ServeMux
	ports    *http.Transport

	Fail       func(op, id string) error
	OnRun      func(id, user string, argv []string) (sandbox.RunResult, bool)
	Image      map[string]string
	IgnoreKeys bool
	APIKey     string
	Cap        time.Duration
	offset     time.Duration
}

// New starts E2B as its two interfaces over HTTP: the control plane at api.<Domain>, and envd in each sandbox. Fail
// returns what goes wrong with a request: a *sandbox.Answer is E2B's answer (in plain text, as a proxy's is, with Again),
// any other error is the connection's.
func New() *Fake {
	f := &Fake{boxes: map[string]*Box{}, keys: map[string]string{}, services: map[string]string{},
		api: http.NewServeMux(), envd: http.NewServeMux()}
	f.api.HandleFunc("POST /v2/sandboxes", f.create)
	f.api.HandleFunc("GET /v2/sandboxes", f.list)
	f.api.HandleFunc("POST /v2/sandboxes/{id}/connect", f.connect)
	f.api.HandleFunc("GET /sandboxes/{id}", f.get)
	f.api.HandleFunc("DELETE /sandboxes/{id}", f.kill)
	f.api.HandleFunc("POST /sandboxes/{id}/pause", f.pauseBox)
	f.api.HandleFunc("POST /sandboxes/{id}/timeout", f.timeout)
	f.api.HandleFunc("PUT /sandboxes/{id}/network", f.network)
	f.envd.HandleFunc("POST /files", f.writeFile)
	f.envd.HandleFunc("POST /process.Process/Start", f.start)
	f.ports = &http.Transport{DisableKeepAlives: true, DialTLSContext: f.dial}
	return f
}

const Domain = "e2b.test"

func (f *Fake) Provider() *e2b.Provider {
	return e2b.NewProvider(cmp.Or(f.APIKey, "key"), Domain, f.Client(), releasefake.Releases())
}

func (f *Fake) Client() *http.Client { return &http.Client{Transport: f} }

type reply struct {
	*httptest.ResponseRecorder
	cut error
}

func (f *Fake) RoundTrip(r *http.Request) (*http.Response, error) {
	if port, id := place(r); port == sandboxlayout.ServicePort {
		if a := f.reachable(id); a != nil {
			w := httptest.NewRecorder()
			answer(w, a)
			return w.Result(), nil
		}
		return f.ports.RoundTrip(r)
	}
	w, served := &reply{ResponseRecorder: httptest.NewRecorder()}, make(chan struct{})
	go func() {
		defer close(served)
		f.ServeHTTP(w, r)
	}()
	select {
	case <-served:
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	if w.cut != nil {
		return nil, w.cut
	}
	res := w.Result()
	res.Request = r
	return res, nil
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	port, id := place(r)
	if port == 0 {
		if k := r.Header.Get("X-API-Key"); k == "" || f.APIKey != "" && k != f.APIKey {
			f.refuse(w, &sandbox.Answer{Status: http.StatusUnauthorized, Message: "Invalid API key"})
			return
		}
		f.api.ServeHTTP(w, r)
		return
	}
	if r.Header.Get("X-Access-Token") != "token-"+id || r.Header.Get("E2b-Sandbox-Id") != id {
		f.refuse(w, &sandbox.Answer{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "no such access token"})
		return
	}
	r.SetPathValue("id", id)
	f.envd.ServeHTTP(w, r)
}

func place(r *http.Request) (port int, id string) {
	name, _, _ := strings.Cut(cmp.Or(r.URL.Host, r.Host), ".")
	p, id, _ := strings.Cut(name, "-")
	port, _ = strconv.Atoi(p)
	return port, id
}

func (f *Fake) refuse(w http.ResponseWriter, err error) {
	a, answered := errors.AsType[*sandbox.Answer](err)
	c, client := w.(*reply)
	switch {
	case answered:
		answer(w, a)
	case client:
		c.cut = err
	default:
		panic(http.ErrAbortHandler)
	}
}

func answer(w http.ResponseWriter, a *sandbox.Answer) {
	if a.Again {
		http.Error(w, a.Message, a.Status)
		return
	}
	writeJSON(w, a.Status, map[string]any{"code": a.Status, "error_code": a.Code, "message": a.Message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (f *Fake) CreateKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.attempts...)
}

func (f *Fake) Keys() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.keys {
		out[k] = v
	}
	return out
}

func (f *Fake) SetGuestUnresponsive(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.boxes[id]; ok {
		b.GuestUnresponsive = true
	}
}

func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *Fake) Box(id string) *Box {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.boxes[id]
	if !ok {
		return nil
	}
	c := *b
	c.Files, c.Dirs = snapshot(b.root)
	return &c
}

func (f *Fake) Boxes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id := range f.boxes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (f *Fake) SetState(id, s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.boxes[id]; ok {
		b.State = s
	}
}

func (f *Fake) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offset += d
}

func (f *Fake) now() time.Time { return time.Now().Add(f.offset) }

func (f *Fake) SetCap(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Cap = d
}

func (f *Fake) SetAutoPause(id string, on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.boxes[id]; ok {
		b.AutoPause = on
	}
}

func (f *Fake) Expire(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.boxes[id]
	if !ok || b.State != e2b.StateRunning {
		return
	}
	if b.AutoPause {
		f.pause(b)
		return
	}
	if b.snap == nil {
		f.remove(b)
		return
	}
	copyTree(b.snap.root, b.root)
	b.owners = maps.Clone(b.snap.owners)
	b.State, b.StartedAt, b.EndAt = e2b.StatePaused, b.snap.startedAt, b.snap.endAt
}

func (f *Fake) clock(b *Box) time.Time {
	now := f.now()
	if !now.After(b.StartedAt) {
		now = b.StartedAt.Add(time.Millisecond)
	}
	return now
}

func (f *Fake) end(b *Box, from time.Time, timeout time.Duration) time.Time {
	end := from.Add(timeout)
	if f.Cap > 0 && end.After(b.StartedAt.Add(f.Cap)) {
		end = b.StartedAt.Add(f.Cap)
	}
	return end
}

func (f *Fake) run(b *Box, timeout time.Duration) {
	if b.State != e2b.StateRunning {
		b.StartedAt = f.clock(b)
	}
	b.State, b.Timeout = e2b.StateRunning, timeout
	b.EndAt = f.end(b, f.now(), timeout)
}

func (f *Fake) pause(b *Box) {
	if b.State != e2b.StateRunning {
		return
	}
	now := f.clock(b)
	snap := b.root + ".snap"
	copyTree(b.root, snap)
	b.snap = &execution{root: snap, owners: maps.Clone(b.owners), startedAt: b.StartedAt, endAt: now}
	b.State, b.EndAt = e2b.StatePaused, now
}

// sync writes everything to the disk. A boot from the disk finds nothing that was written later.
func (b *Box) sync() { copyTree(b.root, b.root+".disk") }

func copyTree(src, dst string) {
	os.RemoveAll(dst)
	filepath.WalkDir(src, func(h string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		to := filepath.Join(dst, strings.TrimPrefix(h, src))
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		switch {
		case d.IsDir():
			os.MkdirAll(to, fi.Mode().Perm())
			os.Chmod(to, fi.Mode().Perm())
		case d.Type()&fs.ModeSymlink != 0:
			if target, err := os.Readlink(h); err == nil {
				os.Symlink(target, to)
			}
		case d.Type().IsRegular():
			if c, err := os.ReadFile(h); err == nil {
				os.WriteFile(to, c, fi.Mode().Perm())
			}
		}
		return nil
	})
}

func (f *Fake) Delete(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.boxes[id]; ok {
		f.remove(b)
	}
}

func (f *Fake) remove(b *Box) {
	for _, of := range []string{"", ".snap", ".disk"} {
		os.RemoveAll(b.root + of)
	}
	delete(f.boxes, b.ID)
}

func (f *Fake) AddBox(b Box) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b.root = f.newRoot(b.ID)
	b.owners = map[string]string{}
	for d := range b.Dirs {
		os.MkdirAll(b.host(d), 0o755)
	}
	for p, c := range b.Files {
		os.MkdirAll(filepath.Dir(b.host(p)), 0o755)
		os.WriteFile(b.host(p), c, 0o644)
	}
	b.Files, b.Dirs = nil, nil
	b.sync()
	if b.StartedAt.IsZero() {
		b.StartedAt = b.Created
	}
	f.boxes[b.ID] = &b
}

func (f *Fake) before(op, id string, lifecycle bool) error {
	if f.Fail != nil {
		if err := f.Fail(op, id); err != nil {
			return err
		}
	}
	if lifecycle {
		f.mu.Lock()
		f.calls = append(f.calls, op+" "+id)
		f.mu.Unlock()
	}
	return nil
}

func notFound(what string) error {
	return &sandbox.Answer{Status: http.StatusNotFound, Message: what + " not found"}
}

func (f *Fake) box(id string, running bool) (*Box, error) {
	b, ok := f.boxes[id]
	if !ok {
		return nil, notFound("sandbox " + id)
	}
	if running && b.State != e2b.StateRunning {
		return nil, &sandbox.Answer{Status: http.StatusBadGateway, Message: "sandbox is paused", Again: true}
	}
	return b, nil
}

func body(r *http.Request, into any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return &sandbox.Answer{Status: http.StatusBadRequest, Message: err.Error()}
	}
	return nil
}

func (f *Fake) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TemplateID string            `json:"templateID"`
		Timeout    int               `json:"timeout"`
		Metadata   map[string]string `json:"metadata"`
		AutoPause  bool              `json:"autoPause"`
		Secure     bool              `json:"secure"`
		Internet   bool              `json:"allow_internet_access"`
	}
	err := body(r, &in)
	if err == nil && (!in.Secure || !in.Internet) {
		err = &sandbox.Answer{Status: http.StatusBadRequest, Message: "the fake makes only secure sandboxes with internet access"}
	}
	if err != nil {
		f.refuse(w, err)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	f.mu.Lock()
	f.attempts = append(f.attempts, key)
	f.mu.Unlock()
	if err := f.before("create", in.Metadata["paddock_agent_id"], true); err != nil {
		f.refuse(w, err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id, again := f.keys[key]
	if key == "" || f.IgnoreKeys || !again {
		id = f.Skip()
		created := f.now().Add(time.Duration(f.n) * time.Millisecond)
		b := &Box{
			ID: id, Template: in.TemplateID, State: e2b.StateRunning, Metadata: in.Metadata, Timeout: time.Duration(in.Timeout) * time.Second,
			AutoPause: in.AutoPause, Created: created, StartedAt: created, root: f.newRoot(id), owners: map[string]string{},
		}
		b.EndAt = f.end(b, created, b.Timeout)
		b.sync()
		f.boxes[id] = b
		if key != "" && !f.IgnoreKeys {
			f.keys[key] = id
		}
	}
	writeJSON(w, http.StatusCreated, map[string]any{"sandboxID": id, "templateID": in.TemplateID, "envdAccessToken": "token-" + id})
}

// Skip uses up an id.
func (f *Fake) Skip() string {
	f.n++
	return fmt.Sprintf("sbx%d", f.n)
}

func (f *Fake) connect(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		Timeout int   `json:"timeout"`
		Memory  *bool `json:"memory"`
	}
	if err := body(r, &in); err != nil {
		f.refuse(w, err)
		return
	}
	op, fromDisk := "resume", in.Memory != nil && !*in.Memory
	if fromDisk {
		op = "resume-disk"
	}
	if err := f.before(op, id, true); err != nil {
		f.refuse(w, err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.box(id, false)
	if err == nil && b.State == e2b.StatePaused && b.GuestUnresponsive {
		if !fromDisk {
			err = &sandbox.Answer{Status: http.StatusConflict, Code: e2b.CodeGuestUnresponsive,
				Message: "the sandbox was paused while its guest agent was not responding; resume it with memory false"}
		}
		b.GuestUnresponsive = !fromDisk
	}
	if err != nil {
		f.refuse(w, err)
		return
	}
	if fromDisk && b.State == e2b.StatePaused {
		copyTree(b.root+".disk", b.root)
	}
	f.run(b, time.Duration(in.Timeout)*time.Second)
	writeJSON(w, http.StatusCreated, map[string]any{"sandboxID": id, "templateID": b.Template, "envdAccessToken": "token-" + id})
}

func (f *Fake) pauseBox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := f.before("pause", id, true); err != nil {
		f.refuse(w, err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.box(id, false)
	if err == nil && b.State != e2b.StateRunning {
		err = &sandbox.Answer{Status: http.StatusConflict, Message: "sandbox " + id + " is already paused"}
	}
	if err != nil {
		f.refuse(w, err)
		return
	}
	f.pause(b)
	w.WriteHeader(http.StatusNoContent)
}

func (f *Fake) kill(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := f.before("kill", id, true); err != nil {
		f.refuse(w, err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.box(id, false)
	if err != nil {
		f.refuse(w, err)
		return
	}
	f.remove(b)
	w.WriteHeader(http.StatusNoContent)
}

// awake finds a sandbox for what E2B does only with one that runs; it calls a paused one not found.
func (f *Fake) awake(id string) (*Box, error) {
	b, err := f.box(id, false)
	if err == nil && b.State != e2b.StateRunning {
		err = notFound("sandbox " + id)
	}
	return b, err
}

func (f *Fake) timeout(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		Timeout int `json:"timeout"`
	}
	err := body(r, &in)
	if err == nil {
		err = f.before("timeout", id, false)
	}
	if err != nil {
		f.refuse(w, err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.awake(id)
	if err != nil {
		f.refuse(w, err)
		return
	}
	b.Timeout = time.Duration(in.Timeout) * time.Second
	b.EndAt = f.end(b, f.now(), b.Timeout)
	w.WriteHeader(http.StatusNoContent)
}

func (f *Fake) network(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		Rules map[string][]struct {
			Transform struct {
				Headers map[string]string `json:"headers"`
			} `json:"transform"`
		} `json:"rules"`
		Internet bool `json:"allow_internet_access"`
	}
	err := body(r, &in)
	if err == nil && !in.Internet {
		err = &sandbox.Answer{Status: http.StatusBadRequest, Message: "the fake makes only sandboxes with internet access"}
	}
	if err == nil {
		err = f.before("network", id, false)
	}
	if err != nil {
		f.refuse(w, err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.awake(id)
	if err != nil {
		f.refuse(w, err)
		return
	}
	b.Rules = map[string]map[string]string{}
	for host, rules := range in.Rules {
		b.Rules[host] = map[string]string{}
		for _, rule := range rules {
			maps.Copy(b.Rules[host], rule.Transform.Headers)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *Fake) get(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := f.before("get", id, false); err != nil {
		f.refuse(w, err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.box(id, false)
	if err != nil {
		f.refuse(w, err)
		return
	}
	out := b.wire()
	out["envdAccessToken"] = "token-" + id
	writeJSON(w, http.StatusOK, out)
}

func (f *Fake) list(w http.ResponseWriter, r *http.Request) {
	metadata, _ := url.ParseQuery(r.URL.Query().Get("metadata"))
	if err := f.before("list", metadata.Get("paddock_agent_id"), false); err != nil {
		f.refuse(w, err)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := []string{}
next:
	for id, b := range f.boxes {
		for k := range metadata {
			if b.Metadata[k] != metadata.Get(k) {
				continue next
			}
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	from := r.URL.Query().Get("nextToken")
	out := []map[string]any{}
	for i, id := range ids {
		if id <= from {
			continue
		}
		out = append(out, f.boxes[id].wire())
		if len(out) == pageSize && i+1 < len(ids) {
			w.Header().Set("X-Next-Token", id)
			break
		}
	}
	writeJSON(w, http.StatusOK, out)
}

const pageSize = 2

func (b *Box) wire() map[string]any {
	onTimeout := "kill"
	if b.AutoPause {
		onTimeout = "pause"
	}
	return map[string]any{
		"sandboxID": b.ID, "templateID": b.Template, "state": b.State, "metadata": b.Metadata, "startedAt": b.StartedAt, "endAt": b.EndAt,
		"lifecycle": map[string]any{"onTimeout": onTimeout}, "envdUnresponsiveAtPause": b.State == e2b.StatePaused && b.GuestUnresponsive,
		"cpuCount": VCPUs, "memoryMB": MemoryGiB * 1024,
	}
}

func writable(user, p string) bool {
	return user == "root" || strings.HasPrefix(p, "/home/"+user+"/") || p == "/home/"+user || strings.HasPrefix(p, "/tmp/")
}

const (
	VCPUs     = 2.0
	MemoryGiB = 0.5
)

func (b *Box) host(p string) string {
	return filepath.Join(b.root, filepath.FromSlash(path.Clean("/"+p)))
}

func (f *Fake) writeFile(w http.ResponseWriter, r *http.Request) {
	id, p, user := r.PathValue("id"), path.Clean(r.URL.Query().Get("path")), r.URL.Query().Get("username")
	if err := f.before("write", id, false); err != nil {
		f.refuse(w, err)
		return
	}
	var data []byte
	file, _, err := r.FormFile("file")
	if err == nil {
		data, err = io.ReadAll(file)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var b *Box
	if err == nil {
		b, err = f.box(id, true)
	}
	if err == nil && !writable(user, p) {
		err = &sandbox.Answer{Status: http.StatusForbidden, Message: "permission denied"}
	}
	if err == nil {
		err = os.MkdirAll(filepath.Dir(b.host(p)), 0o755)
	}
	if err == nil {
		err = os.WriteFile(b.host(p), data, 0o644)
	}
	if err != nil {
		f.refuse(w, err)
		return
	}
	b.owners[p] = user
	writeJSON(w, http.StatusOK, []map[string]string{{"path": p, "name": path.Base(p), "type": "file"}})
}

func (f *Fake) File(id, p string) ([]byte, fs.FileMode, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.box(id, false)
	if err != nil {
		return nil, 0, "", err
	}
	p = path.Clean(p)
	fi, err := os.Stat(b.host(p))
	if err != nil {
		return nil, 0, "", err
	}
	var data []byte
	if !fi.IsDir() {
		if data, err = os.ReadFile(b.host(p)); err != nil {
			return nil, 0, "", err
		}
	}
	owner := b.owners[p]
	if owner == "" {
		owner = "root"
	}
	return data, fi.Mode().Perm(), owner, nil
}

// Listen takes the place of the sandbox service in a sandbox.
func (f *Fake) Listen(id string) net.Listener {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.services[id] = l.Addr().String()
	return grpcws.Listen(context.Background(), l)
}

func (f *Fake) reachable(id string) *sandbox.Answer {
	err := f.before("dial", id, false)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		_, err = f.box(id, true)
	}
	if err == nil && f.services[id] == "" {
		err = errors.New("the sandbox is running but port is not open")
	}
	if err == nil {
		return nil
	}
	return &sandbox.Answer{Status: http.StatusBadGateway, Message: err.Error()}
}

func (f *Fake) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	_, id := place(&http.Request{URL: &url.URL{Host: addr}})
	f.mu.Lock()
	service := f.services[id]
	f.mu.Unlock()
	return (&net.Dialer{}).DialContext(ctx, "tcp", service)
}

func (f *Fake) start(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := f.before("run", id, true); err != nil {
		f.refuse(w, err)
		return
	}
	user, _, _ := r.BasicAuth()
	var in struct {
		Process struct {
			Cmd  string   `json:"cmd"`
			Args []string `json:"args"`
		} `json:"process"`
	}
	_, err := io.CopyN(io.Discard, r.Body, 5)
	if err == nil {
		err = body(r, &in)
	}
	f.mu.Lock()
	var b *Box
	if err == nil {
		b, err = f.box(id, true)
	}
	f.mu.Unlock()
	var res sandbox.RunResult
	if err == nil {
		res, err = f.execute(b, user, append([]string{in.Process.Cmd}, in.Process.Args...))
	}
	if err != nil {
		f.refuse(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/connect+json")
	Message(w, 0, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 7}}})
	Message(w, 0, map[string]any{"event": map[string]any{"data": map[string]any{"stdout": []byte(res.Stdout)}}})
	Message(w, 0, map[string]any{"event": map[string]any{"data": map[string]any{"stderr": []byte(res.Stderr)}}})
	Message(w, 0, map[string]any{"event": map[string]any{"end": map[string]any{"exitCode": res.ExitCode, "exited": true}}})
	Message(w, 2, map[string]any{})
}

// Message writes one message of Connect's stream; the last one has flag 2.
func Message(w io.Writer, flags byte, v any) {
	msg, _ := json.Marshal(v)
	w.Write(append(binary.BigEndian.AppendUint32([]byte{flags}, uint32(len(msg))), msg...))
}

func (f *Fake) execute(b *Box, user string, argv []string) (sandbox.RunResult, error) {
	if len(argv) == 3 && argv[2] == daemonrelease.CheckScript {
		out, errs, code := releasefake.Check(b.root)
		return sandbox.RunResult{ExitCode: code, Stdout: out, Stderr: errs}, nil
	}
	return sandboxtest.Exec(b.root, argv, func(argv []string) (res sandbox.RunResult, ok bool) {
		if f.OnRun != nil {
			res, ok = f.OnRun(b.ID, user, argv)
		}
		if !ok && user == "root" && slices.Equal(argv, []string{"sync"}) {
			f.mu.Lock()
			defer f.mu.Unlock()
			b.sync()
		}
		return res, ok
	})
}

func (f *Fake) Root(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.boxes[id]; ok {
		return b.root
	}
	return ""
}

func (f *Fake) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dir != "" {
		os.RemoveAll(f.dir)
	}
}

func (f *Fake) newRoot(id string) string {
	if f.dir == "" {
		d, err := os.MkdirTemp("", "e2bfake-")
		if err != nil {
			panic(err)
		}
		f.dir, _ = filepath.EvalSymlinks(d)
	}
	root := filepath.Join(f.dir, id)
	os.RemoveAll(root)
	if err := os.MkdirAll(filepath.Join(root, "home/user"), 0o755); err != nil {
		panic(err)
	}
	for p, content := range f.Image {
		h := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(h), 0o755); err != nil {
			panic(err)
		}
		if err := os.WriteFile(h, []byte(content), 0o644); err != nil {
			panic(err)
		}
	}
	return root
}

func snapshot(root string) (map[string][]byte, map[string]bool) {
	files, dirs := map[string][]byte{}, map[string]bool{"/": true}
	filepath.WalkDir(root, func(h string, d fs.DirEntry, err error) error {
		if err != nil || h == root {
			return nil
		}
		p := "/" + filepath.ToSlash(strings.TrimPrefix(h, root+string(filepath.Separator)))
		switch {
		case d.IsDir():
			dirs[p] = true
		case d.Type().IsRegular():
			files[p], _ = os.ReadFile(h)
		}
		return nil
	})
	return files, dirs
}
