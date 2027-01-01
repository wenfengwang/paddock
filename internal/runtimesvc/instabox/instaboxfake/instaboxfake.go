// SPDX-License-Identifier: AGPL-3.0-only

package instaboxfake

import (
	"bytes"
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
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/grpcws"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const Key = "ibk_fake"

type Machine struct {
	ID            string
	Snapshot      string
	State         string
	Metadata      map[string]string
	VCPUs, MemMiB int
	MaxRunMinutes int
	AutoSuspend   *int
	Vault         *bool
	Secrets       []string
	CreatedAt     time.Time
	RunStartedAt  *time.Time
	OperationID   string
	Leases        map[string]time.Time
	DataMoved     bool
	Preserved     *bool
	Reboots       int
	root          string
	owners        map[string]string
}

type operation struct {
	ID      string         `json:"id"`
	Machine string         `json:"machineId"`
	Type    string         `json:"type"`
	State   string         `json:"state"`
	Result  map[string]any `json:"machine,omitempty"`
	polls   int
}

func (o operation) done() bool { return o.State == "succeeded" }

type Exec struct {
	ID, User string
	Argv     []string
}

type replay struct {
	fingerprint string
	status      int
	body        []byte
}

type Fake struct {
	mu       sync.Mutex
	machines map[string]*Machine
	ops      map[string]*operation
	idem     map[string]replay
	n        int
	dir      string
	requests []string
	execs    []Exec
	ports    map[string]string
	services map[string]string
	inside   *http.Transport

	AnyKey     bool
	Polls      int
	PageSize   int
	FreePlan   bool
	ClampPlan  bool
	Fail       func(r *http.Request) *sandbox.Answer
	PortDomain string
	OnRun      func(id, user string, argv []string) (sandbox.RunResult, bool)
	Now        func() time.Time
}

// New starts InstaBox as its interface over HTTP and the hosts of its published ports. Fail returns InstaBox's answer to
// a request that goes wrong: with Again it calls itself retryable.
func New() *Fake {
	f := &Fake{
		machines: map[string]*Machine{}, ops: map[string]*operation{}, idem: map[string]replay{}, ports: map[string]string{},
		services: map[string]string{}, Polls: 1, PageSize: 2, PortDomain: "instabox.test", Now: time.Now,
	}
	f.inside = &http.Transport{DisableKeepAlives: true, DialTLSContext: f.dial}
	return f
}

func (f *Fake) Client() *http.Client { return &http.Client{Transport: f} }

func (f *Fake) Provider() *instabox.Provider {
	return instabox.NewProvider(Key, "", f.Client(), releasefake.Releases())
}

func (f *Fake) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Host, "."+f.PortDomain) {
		return f.inside.RoundTrip(r)
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	res := w.Result()
	res.Request = r
	return res, nil
}

func (f *Fake) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dir != "" {
		os.RemoveAll(f.dir)
	}
}

func (f *Fake) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *Fake) Execs() []Exec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Exec(nil), f.execs...)
}

func (f *Fake) Machine(id string) *Machine {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.machines[id]
	if !ok {
		return nil
	}
	c := *m
	return &c
}

func (f *Fake) Root(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.machines[id]; ok {
		return m.root
	}
	return ""
}

func (f *Fake) SetState(id, s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.machines[id]; ok {
		m.State = s
	}
}

func (f *Fake) AddMachine(m Machine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m.root = f.newRoot(m.ID)
	m.owners = map[string]string{}
	if m.Leases == nil {
		m.Leases = map[string]time.Time{}
	}
	f.machines[m.ID] = &m
}

func (f *Fake) newRoot(id string) string {
	if f.dir == "" {
		d, err := os.MkdirTemp("", "instaboxfake-")
		if err != nil {
			panic(err)
		}
		f.dir, _ = filepath.EvalSymlinks(d)
	}
	root := filepath.Join(f.dir, id)
	os.RemoveAll(root)
	for _, d := range []string{"home/user", "tmp", "data"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			panic(err)
		}
	}
	return root
}

func (m *Machine) host(p string) string {
	return filepath.Join(m.root, filepath.FromSlash(path.Clean("/"+p)))
}

func (m *Machine) wire(f *Fake) map[string]any {
	out := map[string]any{
		"id": m.ID, "name": "box-" + m.ID, "state": m.State, "metadata": m.Metadata, "guestUser": sandboxlayout.User, "operationId": nil,
		"maxRunMinutes": m.MaxRunMinutes, "autoSuspendAfterSeconds": m.AutoSuspend, "runStartedAt": m.RunStartedAt,
		"createdAt": m.CreatedAt, "updatedAt": f.Now(), "spec": map[string]int{"vcpus": m.VCPUs, "memMiB": m.MemMiB, "persistentDiskGiB": 20},
		"runtime": map[string]any{"ready": m.State == "running", "processesPreserved": m.Preserved},
	}
	if m.OperationID != "" {
		out["operationId"] = m.OperationID
	}
	if m.Metadata == nil {
		out["metadata"] = map[string]string{}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, a *sandbox.Answer) {
	writeJSON(w, a.Status, map[string]any{"error": map[string]any{
		"code": a.Code, "message": a.Message, "requestId": "req_fake", "retryable": a.Again, "operationId": nil,
	}})
}

func refusal(status int, code, msg string) *sandbox.Answer {
	return &sandbox.Answer{Status: status, Code: code, Message: msg}
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil {
		r.Body = http.NoBody
	}
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	fail := f.Fail
	f.mu.Unlock()
	if k := r.Header.Get("X-API-Key"); k != Key && (!f.AnyKey || k == "") {
		writeError(w, refusal(http.StatusUnauthorized, "invalid_key", "no such API key"))
		return
	}
	if fail != nil {
		if a := fail(r); a != nil {
			writeError(w, a)
			return
		}
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "v1" {
		writeError(w, refusal(http.StatusNotFound, "not_found", "no route"))
		return
	}
	switch {
	case parts[1] == "operations" && len(parts) == 3 && r.Method == http.MethodGet:
		f.getOperation(w, parts[2])
	case parts[1] == "machines" && len(parts) == 2 && r.Method == http.MethodGet:
		f.list(w, r)
	case parts[1] == "machines" && len(parts) == 2 && r.Method == http.MethodPost:
		f.mutate(w, r, func(body []byte) (int, any) { return f.create(body) })
	case parts[1] == "machines" && len(parts) == 3 && r.Method == http.MethodGet:
		f.get(w, parts[2])
	case parts[1] == "machines" && len(parts) == 3 && r.Method == http.MethodDelete:
		f.mutate(w, r, func([]byte) (int, any) { return f.delete(parts[2], r.Header.Get("X-Confirm-Delete")) })
	case parts[1] == "machines" && len(parts) == 4 && r.Method == http.MethodPost && isLifecycle(parts[3]):
		f.mutate(w, r, func([]byte) (int, any) { return f.lifecycle(parts[2], parts[3]) })
	case parts[1] == "machines" && len(parts) == 5 && parts[3] == "activity-leases":
		f.lease(w, r, parts[2], parts[4])
	case parts[1] == "machines" && len(parts) == 4 && parts[3] == "exec" && r.Method == http.MethodPost:
		f.exec(w, r, parts[2])
	case parts[1] == "machines" && len(parts) == 4 && parts[3] == "files" && r.Method == http.MethodPut:
		f.upload(w, r, parts[2])
	case parts[1] == "machines" && len(parts) == 4 && parts[3] == "ports" && r.Method == http.MethodPost:
		f.publish(w, r, parts[2])
	case parts[1] == "machines" && len(parts) == 4 && parts[3] == "ports" && r.Method == http.MethodGet:
		f.listPorts(w, parts[2])
	default:
		writeError(w, refusal(http.StatusNotFound, "not_found", "no route "+r.Method+" "+r.URL.Path))
	}
}

func isLifecycle(s string) bool {
	return s == "suspend" || s == "resume" || s == "start" || s == "stop"
}

func (f *Fake) mutate(w http.ResponseWriter, r *http.Request, act func(body []byte) (int, any)) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		writeError(w, refusal(http.StatusBadRequest, "bad_request", "Idempotency-Key is required"))
		return
	}
	body, _ := io.ReadAll(r.Body)
	fp := r.Method + " " + r.URL.Path + " " + string(body)
	f.mu.Lock()
	if prev, ok := f.idem[key]; ok {
		f.mu.Unlock()
		if prev.fingerprint != fp {
			writeError(w, refusal(http.StatusConflict, "idempotency_conflict", "the key was used for another request"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Idempotent-Replayed", "true")
		w.WriteHeader(prev.status)
		w.Write(prev.body)
		return
	}
	status, out := act(body)
	var buf bytes.Buffer
	if a, ok := out.(*sandbox.Answer); ok {
		f.mu.Unlock()
		writeError(w, a)
		return
	}
	json.NewEncoder(&buf).Encode(out)
	f.idem[key] = replay{fingerprint: fp, status: status, body: buf.Bytes()}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

type createBody struct {
	Name                    string            `json:"name"`
	TemplateID              string            `json:"templateId"`
	SnapshotID              string            `json:"snapshotId"`
	VCPUs                   int               `json:"vcpus"`
	MemMiB                  int               `json:"memMiB"`
	Metadata                map[string]string `json:"metadata"`
	MaxRunMinutes           *int              `json:"maxRunMinutes"`
	AutoSuspendAfterSeconds *int              `json:"autoSuspendAfterSeconds"`
	Vault                   *bool             `json:"vault"`
	Secrets                 []string          `json:"secrets"`
	DeleteAfterSeconds      int               `json:"deleteAfterSeconds"`
}

func (f *Fake) create(body []byte) (int, any) {
	var req createBody
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return 0, refusal(http.StatusBadRequest, "unknown_field", err.Error())
	}
	if len(req.Metadata) > 32 {
		return 0, refusal(http.StatusBadRequest, "bad_request", "at most 32 metadata keys")
	}
	if f.FreePlan && (req.MaxRunMinutes != nil || req.AutoSuspendAfterSeconds != nil && *req.AutoSuspendAfterSeconds != 1800) {
		return 0, refusal(http.StatusBadRequest, "bad_request", "the free plan sets the max run and a 30 minute idle pause")
	}
	f.n++
	id := fmt.Sprintf("m_fake%04d", f.n)
	md := map[string]string{}
	for k, v := range req.Metadata {
		md[k] = v
	}
	m := &Machine{
		ID: id, Snapshot: req.SnapshotID, State: "creating", Metadata: md, VCPUs: req.VCPUs, MemMiB: req.MemMiB,
		MaxRunMinutes: -1, AutoSuspend: req.AutoSuspendAfterSeconds, Vault: req.Vault, Secrets: req.Secrets,
		CreatedAt: f.Now().Add(time.Duration(f.n) * time.Millisecond), Leases: map[string]time.Time{}, root: f.newRoot(id), owners: map[string]string{},
	}
	if req.MaxRunMinutes != nil {
		m.MaxRunMinutes = *req.MaxRunMinutes
	}
	if f.ClampPlan {
		thirty := 1800
		m.MaxRunMinutes, m.AutoSuspend = 60, &thirty
	}
	if m.VCPUs == 0 {
		m.VCPUs, m.MemMiB = 4, 8192
	}
	f.machines[id] = m
	return http.StatusAccepted, f.startOp(m, "create")
}

func (f *Fake) startOp(m *Machine, typ string) operation {
	f.n++
	op := &operation{ID: fmt.Sprintf("op_fake%04d", f.n), Machine: m.ID, Type: typ, State: "queued"}
	f.ops[op.ID] = op
	m.OperationID = op.ID
	if f.Polls <= 0 {
		f.finish(op)
	}
	return *op
}

func (f *Fake) finish(op *operation) {
	op.State = "succeeded"
	m, ok := f.machines[op.Machine]
	if !ok {
		return
	}
	m.OperationID = ""
	now := f.Now()
	switch op.Type {
	case "create", "start", "resume":
		m.State, m.RunStartedAt = "running", &now
		kept := op.Type == "resume"
		m.Preserved = &kept
	case "suspend":
		m.State, m.RunStartedAt = "suspended", nil
		m.Leases = map[string]time.Time{}
	case "stop":
		m.State, m.RunStartedAt = "stopped", nil
	case "delete":
		os.RemoveAll(m.root)
		delete(f.machines, m.ID)
		return
	}
	op.Result = m.wire(f)
}

func (f *Fake) getOperation(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op, ok := f.ops[id]
	if !ok {
		writeError(w, refusal(http.StatusNotFound, "not_found", "no operation "+id))
		return
	}
	if !op.done() {
		op.polls++
		op.State = "running"
		if op.polls >= f.Polls {
			f.finish(op)
		}
	}
	writeJSON(w, http.StatusOK, op)
}

func (f *Fake) get(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.machines[id]
	if !ok {
		writeError(w, refusal(http.StatusNotFound, "not_found", "no machine "+id))
		return
	}
	writeJSON(w, http.StatusOK, m.wire(f))
}

func (f *Fake) list(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	want := map[string]string{}
	for _, kv := range r.URL.Query()["metadata"] {
		k, v, ok := strings.Cut(kv, ":")
		if !ok {
			writeError(w, refusal(http.StatusBadRequest, "bad_request", "metadata must be key:value"))
			return
		}
		want[k] = v
	}
	var ids []string
next:
	for id, m := range f.machines {
		for k, v := range want {
			if m.Metadata[k] != v {
				continue next
			}
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	start, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || (f.PageSize > 0 && limit > f.PageSize) {
		limit = f.PageSize
	}
	end := len(ids)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	page := []map[string]any{}
	if start < len(ids) {
		for _, id := range ids[start:end] {
			page = append(page, f.machines[id].wire(f))
		}
	}
	out := map[string]any{"machines": page, "nextCursor": nil}
	if end < len(ids) {
		out["nextCursor"] = strconv.Itoa(end)
	}
	writeJSON(w, http.StatusOK, out)
}

func (f *Fake) busy(m *Machine) *sandbox.Answer {
	if m.OperationID == "" {
		return nil
	}
	if op, ok := f.ops[m.OperationID]; ok && !op.done() {
		return &sandbox.Answer{Status: http.StatusConflict, Code: "operation_conflict", Message: "another operation runs", Again: true}
	}
	return nil
}

func (f *Fake) delete(id, confirm string) (int, any) {
	m, ok := f.machines[id]
	if !ok {
		return 0, refusal(http.StatusNotFound, "not_found", "no machine "+id)
	}
	if confirm != id {
		return 0, refusal(http.StatusConflict, "delete_confirmation_required", "send X-Confirm-Delete: "+id)
	}
	if e := f.busy(m); e != nil {
		return 0, e
	}
	m.State = "deleting"
	return http.StatusAccepted, f.startOp(m, "delete")
}

func (f *Fake) lifecycle(id, typ string) (int, any) {
	m, ok := f.machines[id]
	if !ok {
		return 0, refusal(http.StatusNotFound, "not_found", "no machine "+id)
	}
	if e := f.busy(m); e != nil {
		return 0, e
	}
	switch typ {
	case "suspend":
		if m.State != "running" {
			return 0, refusal(http.StatusConflict, "machine_not_running", "machine is "+m.State)
		}
		m.State = "suspending"
	case "resume":
		if m.State != "suspended" {
			return 0, refusal(http.StatusConflict, "operation_conflict", "machine is "+m.State)
		}
		m.State = "resuming"
	case "start":
		if m.State == "running" {
			return 0, refusal(http.StatusConflict, "operation_conflict", "machine is running")
		}
		m.State = "starting"
	case "stop":
		m.State = "stopping"
	}
	return http.StatusAccepted, f.startOp(m, typ)
}

func (f *Fake) lease(w http.ResponseWriter, r *http.Request, id, lease string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.machines[id]
	if !ok {
		writeError(w, refusal(http.StatusNotFound, "not_found", "no machine "+id))
		return
	}
	switch r.Method {
	case http.MethodPut:
		var body struct {
			TTLSeconds int `json:"ttlSeconds"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.TTLSeconds == 0 {
			body.TTLSeconds = 300
		}
		if body.TTLSeconds < 30 || body.TTLSeconds > 3600 {
			writeError(w, refusal(http.StatusBadRequest, "bad_request", "ttlSeconds must be 30 to 3600"))
			return
		}
		if m.State != "running" {
			writeError(w, refusal(http.StatusConflict, "machine_not_running", "machine is "+m.State))
			return
		}
		exp := f.Now().Add(time.Duration(body.TTLSeconds) * time.Second)
		m.Leases[lease] = exp
		writeJSON(w, http.StatusOK, map[string]any{"id": lease, "machineId": id, "expiresAt": exp})
	case http.MethodDelete:
		if _, ok := m.Leases[lease]; !ok {
			writeError(w, refusal(http.StatusNotFound, "not_found", "no lease "+lease))
			return
		}
		delete(m.Leases, lease)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, refusal(http.StatusMethodNotAllowed, "bad_request", "method"))
	}
}

func (f *Fake) runningMachine(id string) (*Machine, *sandbox.Answer) {
	m, ok := f.machines[id]
	if !ok {
		return nil, refusal(http.StatusNotFound, "not_found", "no machine "+id)
	}
	if m.State != "running" {
		return nil, refusal(http.StatusConflict, "machine_not_running", "machine is "+m.State)
	}
	return m, nil
}

func (f *Fake) exec(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Argv      []string `json:"argv"`
		NoHistory bool     `json:"noHistory"`
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || len(req.Argv) == 0 || r.Header.Get("Accept") != "text/event-stream" {
		writeError(w, refusal(http.StatusBadRequest, "bad_request", "the fake runs argv and answers with a stream"))
		return
	}
	f.mu.Lock()
	m, e := f.runningMachine(id)
	if e != nil {
		f.mu.Unlock()
		writeError(w, e)
		return
	}
	user, argv := sandboxlayout.User, req.Argv
	if len(argv) > 3 && argv[0] == "sudo" && argv[1] == "-n" && argv[2] == "--" {
		user, argv = "root", argv[3:]
	}
	f.execs = append(f.execs, Exec{ID: id, User: user, Argv: argv})
	res, handled := f.builtin(m, user, argv)
	onRun := f.OnRun
	f.mu.Unlock()
	if !handled {
		var err error
		if res, err = sandboxtest.Exec(m.root, argv, func(argv []string) (sandbox.RunResult, bool) {
			if onRun == nil {
				return sandbox.RunResult{}, user != "root"
			}
			res, ok := onRun(id, user, argv)
			return res, ok || user != "root"
		}); err != nil {
			res = sandbox.RunResult{ExitCode: 127, Stderr: err.Error()}
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, ": keepalive\n\n")
	cut := len(res.Stdout) > maxOutput || len(res.Stderr) > maxOutput
	for _, ev := range []struct{ name, data string }{{"stdout", res.Stdout}, {"stderr", res.Stderr}} {
		ev.data = ev.data[:min(len(ev.data), maxOutput)]
		for size := max(7, len(ev.data)/16); len(ev.data) > 0; {
			n := min(len(ev.data), size)
			b, _ := json.Marshal(map[string]string{"data": ev.data[:n]})
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, b)
			ev.data = ev.data[n:]
		}
	}
	fmt.Fprintf(w, "event: exit\ndata: {\"exitCode\":%d,\"stdout\":\"\",\"stderr\":\"\",\"timedOut\":false,\"truncated\":%v}\n\n", res.ExitCode, cut)
}

const maxOutput = 1 << 20

func (f *Fake) builtin(m *Machine, user string, argv []string) (sandbox.RunResult, bool) {
	switch {
	case len(argv) == 3 && argv[2] == daemonrelease.CheckScript:
		out, errs, code := releasefake.Check(m.host("/"))
		return sandbox.RunResult{ExitCode: code, Stdout: out, Stderr: errs}, true
	case len(argv) == 3 && argv[0] == "/bin/sh" && strings.HasPrefix(argv[2], "set -e\n[ -d /data ]"):
		if user != "root" {
			return sandbox.RunResult{ExitCode: 1, Stderr: "mount: must be superuser"}, true
		}
		m.DataMoved = true
		return sandbox.RunResult{}, true
	case len(argv) == 3 && argv[0] == "/bin/sh" && strings.HasPrefix(argv[2], "for p in $(ps -eo pid=)"):
		if user != "root" {
			return sandbox.RunResult{ExitCode: 1, Stderr: "kill: operation not permitted"}, true
		}
		m.Reboots++
		return sandbox.RunResult{}, true
	}
	return sandbox.RunResult{}, false
}

func (f *Fake) File(id, p string) ([]byte, fs.FileMode, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.machines[id]
	if !ok {
		return nil, 0, "", fs.ErrNotExist
	}
	p = path.Clean(p)
	fi, err := os.Stat(m.host(p))
	if err != nil {
		return nil, 0, "", err
	}
	var data []byte
	if !fi.IsDir() {
		if data, err = os.ReadFile(m.host(p)); err != nil {
			return nil, 0, "", err
		}
	}
	owner := m.owners[p]
	if owner == "" {
		owner = "root"
	}
	return data, fi.Mode().Perm(), owner, nil
}

// Listen takes the place of the sandbox service in a machine.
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

func (f *Fake) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(addr)
	f.mu.Lock()
	id := f.ports[host]
	m, service := f.machines[id], f.services[id]
	f.mu.Unlock()
	if m == nil || m.State != "running" || service == "" {
		return nil, fmt.Errorf("dial %s: nothing listens there", addr)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", service)
}

func writable(p string) bool {
	p = path.Clean(p)
	for _, dir := range []string{"/home/user", "/tmp", "/data"} {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}

func hostError(p string, err error) *sandbox.Answer {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return refusal(http.StatusNotFound, "not_found", p+" not found")
	case errors.Is(err, fs.ErrPermission):
		return refusal(http.StatusForbidden, "permission_denied", "permission denied")
	}
	return refusal(http.StatusInternalServerError, "internal", err.Error())
}

func (f *Fake) upload(w http.ResponseWriter, r *http.Request, id string) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, refusal(http.StatusBadRequest, "bad_request", err.Error()))
		return
	}
	q := r.URL.Query()
	p := path.Clean(q.Get("path"))
	f.mu.Lock()
	defer f.mu.Unlock()
	m, e := f.runningMachine(id)
	if e != nil {
		writeError(w, e)
		return
	}
	if !path.IsAbs(p) {
		writeError(w, refusal(http.StatusBadRequest, "bad_request", "path must be absolute"))
		return
	}
	if !writable(p) {
		writeError(w, refusal(http.StatusForbidden, "permission_denied", "permission denied"))
		return
	}
	h := m.host(p)
	if fi, err := os.Stat(h); err == nil && fi.IsDir() {
		writeError(w, refusal(http.StatusConflict, "not_a_file", p+" is a directory"))
		return
	}
	if _, err := os.Stat(filepath.Dir(h)); err != nil {
		if q.Get("parents") != "true" {
			writeError(w, refusal(http.StatusNotFound, "missing_parent", "missing parent of "+p))
			return
		}
		if err := os.MkdirAll(filepath.Dir(h), 0o755); err != nil {
			writeError(w, hostError(p, err))
			return
		}
	}
	mode := os.FileMode(0o644)
	if s := q.Get("mode"); s != "" {
		if n, err := strconv.ParseUint(s, 8, 32); err == nil {
			mode = os.FileMode(n)
		}
	}
	_, existed := os.Lstat(h)
	tmp := h + ".upload"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		writeError(w, hostError(p, err))
		return
	}
	if err := os.Rename(tmp, h); err != nil {
		writeError(w, hostError(p, err))
		return
	}
	m.owners[p] = sandboxlayout.User
	status := http.StatusCreated
	if existed == nil {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"path": p, "size": len(data), "mode": fmt.Sprintf("%04o", mode), "created": status == http.StatusCreated})
}

func (f *Fake) publish(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Port int    `json:"port"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Port != sandboxlayout.ServicePort {
		writeError(w, refusal(http.StatusBadRequest, "bad_request", "the fake publishes only the sandbox service's port"))
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	host := f.portHost(id)
	switch {
	case f.machines[id] == nil:
		writeError(w, refusal(http.StatusNotFound, "not_found", "no such machine"))
	case f.ports[host] != "":
		writeError(w, refusal(http.StatusConflict, "conflict", "the port is published already"))
	default:
		f.ports[host] = id
		writeJSON(w, http.StatusCreated, f.port(id))
	}
}

func (f *Fake) portHost(id string) string {
	return fmt.Sprintf("%d-%s.%s", sandboxlayout.ServicePort, strings.TrimPrefix(id, "m_"), f.PortDomain)
}

func (f *Fake) port(id string) map[string]any {
	return map[string]any{"port": sandboxlayout.ServicePort, "name": "paddock", "machineId": id, "url": "https://" + f.portHost(id)}
}

func (f *Fake) listPorts(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.machines[id] == nil {
		writeError(w, refusal(http.StatusNotFound, "not_found", "no such machine"))
		return
	}
	ports := []map[string]any{}
	if f.ports[f.portHost(id)] != "" {
		ports = append(ports, f.port(id))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ports": ports})
}
