// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/wenfengwang/paddock/internal/daemon/statusdir"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	statusQueued  = "queued"
	statusRunning = "running"
	statusDone    = "done"
	statusFailed  = "failed"
	statusDropped = "dropped"
)

type record struct {
	Number     int64          `json:"number"`
	Status     string         `json:"status"`
	Reason     string         `json:"reason,omitempty"`
	ReceivedAt string         `json:"receivedAt"`
	Request    *recordRequest `json:"request,omitempty"`
	Tick       *tick          `json:"tick,omitempty"`
	Runs       []*recordRun   `json:"runs"`

	file string
	body []byte
}

type recordRequest struct {
	Method  string          `json:"method"`
	URL     string          `json:"url"`
	Headers headers         `json:"headers"`
	Body    json.RawMessage `json:"body,omitempty"`
}

type recordRun struct {
	Commit     string           `json:"commit"`
	StartedAt  string           `json:"startedAt"`
	DurationMs *int64           `json:"durationMs"`
	Error      *string          `json:"error"`
	Output     string           `json:"output"`
	Response   *recordResponse  `json:"response"`
	Messages   []*recordMessage `json:"messages"`
}

type recordResponse struct {
	Status  int32           `json:"status"`
	Headers headers         `json:"headers"`
	Body    json.RawMessage `json:"body"`
}

type recordMessage struct {
	Session   string `json:"session"`
	SessionID string `json:"sessionId,omitempty"`
	ID        string `json:"id,omitempty"`
	Duplicate bool   `json:"duplicate,omitempty"`
}

type entryRecord struct {
	Name         string  `json:"name"`
	File         string  `json:"file"`
	Status       string  `json:"status"`
	URL          *string `json:"url"`
	NextRunAt    *string `json:"nextRunAt"`
	Commit       string  `json:"commit"`
	QueuedEvents int64   `json:"queuedEvents"`
	FailedEvents int64   `json:"failedEvents"`
	Error        *string `json:"error"`
}

func requested(q *linkv1.InboxRequest) *recordRequest {
	if q == nil {
		return nil
	}
	return &recordRequest{Method: q.GetMethod(), URL: q.GetUrl(), Headers: q.GetHeaders()}
}

// input is what the function gets. What came with the event is kept in the record, with the bytes of the body beside it.
func (r *record) input(ev *linkv1.InboxEvent, at string) *input {
	if ev.GetInput() != nil {
		r.ReceivedAt, r.Tick, r.Request = ev.GetReceivedAt(), nil, requested(ev.GetRequest())
	}
	if t := ev.GetTick(); t != nil {
		r.Tick = &tick{ScheduledAt: t.GetScheduledAt()}
	}
	if r.Tick != nil {
		r.Tick.StartedAt = at
		return &input{tick: r.Tick}
	}
	body := ev.GetRequest().GetBody()
	switch {
	case ev.GetRequest() != nil:
		r.Request.Body, r.body = readable(body, r.Request.Headers, filepath.Base(r.file)+".body"), body
	case r.Request == nil || r.Request.Body == nil:
		return nil
	case string(r.Request.Body) != `""`:
		var err error
		if body, err = os.ReadFile(r.file + ".body"); err != nil {
			return nil
		}
	}
	return &input{request: &linkv1.InboxRequest{Method: r.Request.Method, Url: r.Request.URL, Headers: r.Request.Headers, Body: body}}
}

func (r *record) start(commit, at string) *recordRun {
	r.cut()
	run := &recordRun{Commit: short(commit), StartedAt: at, Messages: []*recordMessage{}}
	r.Status, r.Reason, r.Runs = statusRunning, "", append(r.Runs, run)
	return run
}

func (r *record) cut() {
	r.Status = statusQueued
	if q := r.Request; q != nil && (q.Method == "GET" || q.Method == "OPTIONS") {
		r.Status = statusFailed
	}
	for _, run := range r.Runs {
		if run.DurationMs == nil && run.Error == nil {
			why := "paddockd stopped during this run"
			run.Error = &why
		}
	}
}

func (r *recordRun) end(fin *linkv1.FinishInboxRunRequest, output string) {
	ms := fin.GetDurationMs()
	r.DurationMs, r.Output = &ms, output
	if res := fin.GetResponse(); res != nil {
		r.Response = &recordResponse{Status: res.GetStatus(), Headers: res.GetHeaders(), Body: readable(res.GetBody(), res.GetHeaders(), "")}
	}
	for _, m := range fin.GetMessages() {
		r.Messages = append(r.Messages, &recordMessage{Session: m.GetSession(), ID: m.GetId()})
	}
}

func (r *recordRun) delivered(sent []*linkv1.InboxDelivery) {
	for i, d := range sent[:min(len(sent), len(r.Messages))] {
		r.Messages[i].SessionID, r.Messages[i].Duplicate = d.GetSessionId(), d.GetDuplicate()
	}
}

// conclude says how a run went, and whether it is the last one of its event.
func (r *record) conclude(run *recordRun, fail *failure) bool {
	status := statusDone
	if fail != nil {
		status = statusFailed
		run.Error, run.Messages = &fail.text, []*recordMessage{}
	}
	last := run == r.Runs[len(r.Runs)-1]
	if last {
		r.Status = status
	}
	return last
}

type headers []*linkv1.HttpHeader

func (h headers) get(name string) string {
	for _, kv := range h {
		if strings.EqualFold(kv.GetName(), name) {
			return kv.GetValue()
		}
	}
	return ""
}

func (h headers) MarshalJSON() ([]byte, error) {
	var names []string
	values := map[string][]string{}
	for _, kv := range h {
		if values[kv.GetName()] == nil {
			names = append(names, kv.GetName())
		}
		values[kv.GetName()] = append(values[kv.GetName()], kv.GetValue())
	}
	var b [][]byte
	for _, name := range names {
		between := ", "
		if name == "cookie" {
			between = "; "
		}
		b = append(b, slices.Concat(quote(name), []byte(":"), quote(strings.Join(values[name], between))))
	}
	return slices.Concat([]byte("{"), bytes.Join(b, []byte(",")), []byte("}")), nil
}

func (h *headers) UnmarshalJSON(b []byte) error {
	*h = headers{}
	d := json.NewDecoder(bytes.NewReader(b))
	if _, err := d.Token(); err != nil {
		return err
	}
	for d.More() {
		name, _ := d.Token()
		value, err := d.Token()
		if err != nil {
			return err
		}
		*h = append(*h, &linkv1.HttpHeader{Name: fmt.Sprint(name), Value: fmt.Sprint(value)})
	}
	return nil
}

func quote(s string) []byte { return bytes.TrimSuffix(statusdir.Encode(s), []byte("\n")) }

func readable(body []byte, h headers, file string) json.RawMessage {
	kind := h.get("content-type")
	if !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
		note := fmt.Sprintf("%d bytes", len(body))
		if kind != "" {
			note += " of " + kind
		}
		if file != "" {
			note += ", in " + file
		}
		return quote("(" + note + ")")
	}
	text := bytes.TrimSpace(body)
	structured := bytes.HasPrefix(text, []byte("{")) || bytes.HasPrefix(text, []byte("[")) || strings.Contains(kind, "json")
	if structured && json.Valid(text) {
		return text
	}
	return quote(string(body))
}
