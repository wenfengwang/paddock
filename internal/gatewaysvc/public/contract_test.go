// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"bytes"
	"encoding/json"
	"mime"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

const (
	openapiFile = "../../../api/openapi/paddock.v1.yaml"
	schemaDir   = "../../../api/schema/v1/"
	schemaBase  = "https://api.paddockai.dev/schema/v1/"
)

type response struct {
	Ref     string `yaml:"$ref"`
	Content map[string]struct {
		Schema struct {
			Ref   string `yaml:"$ref"`
			AnyOf []struct {
				Ref  string `yaml:"$ref"`
				Type string `yaml:"type"`
			} `yaml:"anyOf"`
		} `yaml:"schema"`
	} `yaml:"content"`
}

type operation struct {
	Responses map[string]response `yaml:"responses"`
}

type contract struct {
	paths     map[string]map[string]operation
	responses map[string]response
	compiler  *jsonschema.Compiler
	public    map[string]bool
	compiled  map[string]*jsonschema.Schema
	mu        sync.Mutex
}

func loadContract(t testing.TB) *contract {
	t.Helper()
	raw, err := os.ReadFile(openapiFile)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths      map[string]map[string]operation `yaml:"paths"`
		Components struct {
			Responses map[string]response `yaml:"responses"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	c := &contract{paths: doc.Paths, responses: doc.Components.Responses, compiler: jsonschema.NewCompiler(), public: map[string]bool{}, compiled: map[string]*jsonschema.Schema{}}
	c.compiler.DefaultDraft(jsonschema.Draft2020)
	names, _ := filepath.Glob(schemaDir + "*.schema.json")
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.compiler.AddResource(schemaBase+filepath.Base(name), doc); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(name, "public") {
			var defs struct {
				Defs map[string]json.RawMessage `json:"$defs"`
			}
			_ = json.Unmarshal(data, &defs)
			for k := range defs.Defs {
				c.public[k] = true
			}
		}
	}
	return c
}

func (c *contract) validate(t testing.TB, name string, raw []byte) {
	t.Helper()
	if err := c.mismatch(name, raw); err != nil {
		t.Errorf("the body does not match the generated %s: %v\n%s", name, err, raw)
	}
}

func (c *contract) mismatch(name string, raw []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.compiled[name]
	if s == nil {
		file := "paddock.core.v1.schema.json"
		if c.public[name] {
			file = "paddock.public.v1.schema.json"
		}
		var err error
		if s, err = c.compiler.Compile(schemaBase + file + "#/$defs/" + name); err != nil {
			return err
		}
		c.compiled[name] = s
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	return s.Validate(v)
}

func (c *contract) operation(method, path string) (operation, bool) {
	path, _, _ = strings.Cut(path, "?")
	segs := strings.Split(path, "/")
	for tmpl, ops := range c.paths {
		ts := strings.Split(tmpl, "/")
		if len(ts) != len(segs) && (len(ts) > len(segs) || ts[len(ts)-1] != "{path}") {
			continue
		}
		match := true
		for i := range ts {
			if ts[i] != segs[i] && !strings.HasPrefix(ts[i], "{") {
				match = false
				break
			}
		}
		if op, ok := ops[strings.ToLower(method)]; match && ok {
			return op, true
		}
	}
	return operation{}, false
}

func refName(ref string) string { return ref[strings.LastIndex(ref, "/")+1:] }

func (c *contract) check(t testing.TB, method, path string, status int, contentType string, raw []byte) {
	t.Helper()
	op, ok := c.operation(method, path)
	if !ok {
		if status != 404 {
			t.Errorf("%s %s is not in the generated OpenAPI", method, path)
		}
		c.checkMedia(t, method, path, "application/json", contentType)
		c.validate(t, "ErrorResponse", raw)
		return
	}
	r, ok := op.Responses[strconv.Itoa(status)]
	if !ok && status >= 400 {
		r, ok = op.Responses["default"]
	}
	if !ok {
		t.Errorf("%s %s answered %d, which the OpenAPI does not declare", method, path, status)
		return
	}
	if r.Ref != "" {
		if r, ok = c.responses[refName(r.Ref)]; !ok {
			t.Errorf("%s %s: the response %d refers to an unknown response", method, path, status)
			return
		}
	}
	if len(r.Content) == 0 {
		if contentType != "" || len(raw) > 0 {
			t.Errorf("%s %s: %d declares no body, got %q %s", method, path, status, contentType, raw)
		}
		return
	}
	if len(r.Content) != 1 {
		t.Errorf("%s %s: %d declares %d media types", method, path, status, len(r.Content))
		return
	}
	for media, ct := range r.Content {
		c.checkMedia(t, method, path, media, contentType)
		if media != "application/json" {
			continue
		}
		ref, nullable := ct.Schema.Ref, false
		if ref == "" && len(ct.Schema.AnyOf) == 2 && ct.Schema.AnyOf[1].Type == "null" {
			ref, nullable = ct.Schema.AnyOf[0].Ref, true
		}
		if ref == "" {
			t.Errorf("%s %s: %d declares JSON with no schema", method, path, status)
			continue
		}
		if nullable && string(raw) == "null" {
			continue
		}
		c.validate(t, refName(ref), raw)
	}
}

func (c *contract) checkMedia(t testing.TB, method, path, want, contentType string) {
	t.Helper()
	got, _, err := mime.ParseMediaType(contentType)
	if err != nil || got != want {
		t.Errorf("%s %s: Content-Type %q, want %s", method, path, contentType, want)
	}
}

var watchFrames = map[string]string{"snapshot": "Snapshot", "thread": "Thread", "turn": "Turn", "item": "Item", "delta": "Delta",
	"task": "Task", "marker": "Marker", "synced": "Synced", "end": "End",
	"agent": "Agent", "session": "Session", "sessionDeleted": "SessionDeleted", "live": "Live"}

func (c *contract) checkFrame(t testing.TB, path, event string, data []byte) {
	t.Helper()
	name := map[string]string{"event": "Event", "live": "Event", "synced": "StreamSynced", "end": "StreamEnd"}[event]
	if p, _, _ := strings.Cut(path, "?"); strings.HasSuffix(p, "/watch") {
		prefix := "SessionWatchFrame"
		switch {
		case strings.HasSuffix(p, "/sessions/watch"):
			prefix = "SessionsWatchFrame"
		case strings.HasPrefix(p, "/v1/agents/"):
			prefix = "AgentWatchFrame"
		}
		name = ""
		if k := watchFrames[event]; k != "" {
			name = prefix + k
		}
	}
	if name == "" {
		t.Errorf("an unknown stream frame %q", event)
		return
	}
	c.validate(t, name, data)
}

func TestTheContractCheckRefusesAMismatch(t *testing.T) {
	c := loadContract(t)
	good := `{"messageId":"msg_1","sessionId":"ses_1"}`
	if err := c.mismatch("SendReceipt", []byte(good)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"SendReceipt":   `{"messageId":"msg_1"}`,
		"ErrorResponse": `{"error":{"code":"nope","message":"","details":{}}}`,
		"Event":         `{"id":"evt_1","seq":1,"type":"session.turn.ended","agentId":"agt_1","sessionId":null,"threadId":null,"turnId":null,"actor":{"kind":"system","id":null,"name":null},"cause":null,"occurredAt":"2026-12-03T10:00:00.000Z","recordedAt":"2026-12-03T10:00:00.000Z","data":{}}`,
	} {
		if c.mismatch(name, []byte(raw)) == nil {
			t.Errorf("%s accepts %s", name, raw)
		}
	}
	if ref := c.responses["Error"].Content["application/json"].Schema.Ref; refName(ref) != "ErrorResponse" {
		t.Fatalf("the shared error response is %q", ref)
	}
	if _, ok := c.operation("POST", "/v1/sessions/ses_1/messages"); !ok {
		t.Fatal("the send route is not found in the OpenAPI")
	}
}
