// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"gopkg.in/yaml.v3"

	"github.com/wenfengwang/paddock/internal/corejson"
	_ "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

const (
	openAPIPath = "../../api/openapi/paddock.v1.yaml"
	schemaDir   = "../../api/schema/v1/"
	schemaBase  = "https://api.paddockai.dev/schema/v1/"
)

type contract struct {
	doc      map[string]any
	compiler *jsonschema.Compiler
	defs     map[string]string
	schemas  map[string]*jsonschema.Schema
}

func loadContract(t *testing.T) *contract {
	t.Helper()
	raw, err := os.ReadFile(openAPIPath)
	if err != nil {
		t.Fatal(err)
	}
	c := &contract{compiler: jsonschema.NewCompiler(), defs: map[string]string{}, schemas: map[string]*jsonschema.Schema{}}
	if err := yaml.Unmarshal(raw, &c.doc); err != nil {
		t.Fatal(err)
	}
	c.compiler.DefaultDraft(jsonschema.Draft2020)
	names, err := filepath.Glob(schemaDir + "*.schema.json")
	if err != nil || len(names) == 0 {
		t.Fatalf("no generated schema in %s: %v", schemaDir, err)
	}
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
		pkg := strings.TrimSuffix(filepath.Base(name), ".schema.json")
		for def := range doc.(map[string]any)["$defs"].(map[string]any) {
			if _, ok := c.defs[def]; !ok || pkg == "paddock.public.v1" {
				c.defs[def] = pkg
			}
		}
	}
	return c
}

func get(m any, keys ...string) any {
	for _, k := range keys {
		mm, ok := m.(map[string]any)
		if !ok {
			return nil
		}
		m = mm[k]
	}
	return m
}

func (c *contract) resolve(v any) any {
	ref, ok := get(v, "$ref").(string)
	if !ok {
		return v
	}
	keys := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	return get(c.doc, keys...)
}

func (c *contract) schema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	if s := c.schemas[name]; s != nil {
		return s
	}
	pkg, ok := c.defs[name]
	if !ok {
		t.Fatalf("no generated schema %s", name)
	}
	s, err := c.compiler.Compile(schemaBase + pkg + ".schema.json#/$defs/" + name)
	if err != nil {
		t.Fatal(err)
	}
	c.schemas[name] = s
	return s
}

func (c *contract) check(t *testing.T, method, pattern string, r result) {
	t.Helper()
	op := get(c.doc, "paths", pattern, strings.ToLower(method))
	if op == nil {
		t.Fatalf("the OpenAPI document has no %s %s", method, pattern)
	}
	resp := get(op, "responses", strconv.Itoa(r.status))
	if resp == nil && r.status >= 400 {
		resp = get(op, "responses", "default")
	}
	if resp == nil {
		t.Fatalf("%s %s: status %d is not declared: %s", method, pattern, r.status, r.body)
	}
	resp = c.resolve(resp)
	if r.header.Get("Request-Id") == "" {
		t.Errorf("%s %s: no Request-Id", method, pattern)
	}
	for _, h := range []string{"Idempotent-Replayed", "Content-Range"} {
		if r.header.Get(h) != "" && get(resp, "headers", h) == nil {
			t.Errorf("%s %s %d: %s is not declared", method, pattern, r.status, h)
		}
	}
	content, _ := get(resp, "content").(map[string]any)
	if len(content) == 0 {
		if len(r.body) != 0 {
			t.Errorf("%s %s %d: a body where none is declared: %s", method, pattern, r.status, r.body)
		}
		return
	}
	if content["*/*"] != nil || content["text/event-stream"] != nil {
		return
	}
	ref, _ := get(content, "application/json", "schema", "$ref").(string)
	if ref == "" || !strings.HasPrefix(r.header.Get("Content-Type"), "application/json") {
		t.Fatalf("%s %s %d: want an application/json body of a declared schema, got %q", method, pattern, r.status, r.header.Get("Content-Type"))
	}
	name := strings.TrimPrefix(ref, "#/components/schemas/")
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(r.body))
	if err != nil {
		t.Fatalf("%s %s: %v: %s", method, pattern, err, r.body)
	}
	if err := c.schema(t, name).Validate(v); err != nil {
		t.Errorf("%s %s %d: the body does not match %s: %v\n%s", method, pattern, r.status, name, err, r.body)
	}
	mt, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(c.defs[name] + "." + name))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	m := mt.New().Interface()
	if err := corejson.Unmarshal(r.body, m); err != nil {
		t.Errorf("%s %s: the body is not a %s: %v\n%s", method, pattern, name, err, r.body)
		return
	}
	again, err := corejson.Marshal(proto.Clone(m))
	if err != nil || !bytes.Equal(again, r.body) {
		t.Errorf("%s %s: the body is not in the codec's form:\n%s\n%s", method, pattern, r.body, again)
	}
}
