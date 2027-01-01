// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

type operation struct {
	method     protoreflect.MethodDescriptor
	stream     protoreflect.MethodDescriptor
	verb       string
	template   string
	path       string
	pathFields []string
	body       string
	route      map[string]bool
	text       map[string]string
}

func (op *operation) stored() bool {
	return op.verb != "get" && !op.route["no_receipt"] && !op.route["by_message_id"]
}

var pathVar = regexp.MustCompile(`\{([a-z_]+)(=[^}]*)?\}`)

func (op *operation) messages() []protoreflect.MessageDescriptor {
	out := []protoreflect.MessageDescriptor{op.method.Output()}
	if op.method.IsStreamingClient() || (op.body == "*" && len(op.pathFields) == 0) {
		out = append(out, op.method.Input())
	}
	if op.body != "" && op.body != "*" {
		if fd := op.method.Input().Fields().ByName(protoreflect.Name(op.body)); fd != nil && fd.Kind() == protoreflect.MessageKind {
			out = append(out, fd.Message())
		}
	}
	if op.stream != nil {
		out = append(out, op.stream.Output())
	}
	return out
}

func (op *operation) requestMessages() []protoreflect.MessageDescriptor {
	input := op.method.Input()
	if op.method.IsStreamingClient() || op.body == "*" {
		return []protoreflect.MessageDescriptor{input}
	}
	if fd := input.Fields().ByName(protoreflect.Name(op.body)); op.body != "" && fd != nil && fd.Kind() == protoreflect.MessageKind {
		return []protoreflect.MessageDescriptor{fd.Message()}
	}
	return nil
}

func (op *operation) responseMessages() []protoreflect.MessageDescriptor {
	out := []protoreflect.MessageDescriptor{op.method.Output()}
	if op.stream != nil {
		out = append(out, op.stream.Output())
	}
	return out
}

func (m *model) loadOperations() error {
	seen := map[string]*operation{}
	var err error
	m.files.RangeFilesByPackage(publicPackage, func(f protoreflect.FileDescriptor) bool {
		for _, sd := range each(f.Services()) {
			m.services = append(m.services, sd)
			for _, md := range each(sd.Methods()) {
				if err = m.addOperation(seen, md); err != nil {
					return false
				}
			}
		}
		return true
	})
	return err
}

func (m *model) addOperation(seen map[string]*operation, md protoreflect.MethodDescriptor) error {
	http, ok := options[md.FullName()]["http"]
	if !ok {
		return fmt.Errorf("%s has no google.api.http option", md.FullName())
	}
	rule := http.Message()
	op := &operation{method: md, route: map[string]bool{}, text: map[string]string{}}
	if route, ok := options[md.FullName()]["route"]; ok {
		route.Message().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			switch v := v.Interface().(type) {
			case string:
				op.text[string(fd.Name())] = v
			case bool:
				op.route[string(fd.Name())] = v
			}
			return true
		})
	}
	for _, verb := range []string{"get", "post", "put", "patch", "delete"} {
		if fd := rule.Descriptor().Fields().ByName(protoreflect.Name(verb)); rule.Has(fd) {
			op.verb, op.template = verb, rule.Get(fd).String()
		}
	}
	if op.verb == "" {
		return fmt.Errorf("%s: google.api.http has no method", md.FullName())
	}
	op.body = rule.Get(rule.Descriptor().Fields().ByName("body")).String()
	op.path = pathVar.ReplaceAllStringFunc(op.template, func(s string) string {
		name := pathVar.FindStringSubmatch(s)[1]
		op.pathFields = append(op.pathFields, name)
		return "{" + paramName(md.Input(), name) + "}"
	})
	key := op.verb + " " + op.path
	if prev, ok := seen[key]; ok {
		if prev.stream != nil || prev.method.IsStreamingServer() || !md.IsStreamingServer() || md.IsStreamingClient() {
			return fmt.Errorf("%s and %s share %s; only a unary method and a server-streaming one may", prev.method.FullName(), md.FullName(), key)
		}
		prev.stream = md
		return nil
	}
	seen[key] = op
	m.ops = append(m.ops, op)
	return nil
}

func paramName(input protoreflect.MessageDescriptor, name string) string {
	if fd := input.Fields().ByName(protoreflect.Name(name)); fd != nil {
		return fd.JSONName()
	}
	return lowerFirst(camel(name))
}

func componentRef(md protoreflect.MessageDescriptor) string {
	return "#/components/schemas/" + string(md.Name())
}

func (m *model) openAPI() (*obj, error) {
	doc := newObj().set("openapi", "3.1.0")
	doc.set("info", newObj().
		set("title", "paddock API").
		set("version", "0.1.0").
		set("description", "The public HTTP API of paddock. Every body is JSON written by the log codec: camelCase names, null for an unset nullable field, RFC 3339 UTC times with milliseconds, and enum values as strings. Clients accept fields, event types, message kinds and enum values they do not know."))
	doc.set("servers", []any{newObj().
		set("url", "{origin}").
		set("description", "The deployment's API; every path starts with /v1.").
		set("variables", newObj().set("origin", newObj().
			set("default", "http://127.0.0.1:8080").
			set("description", "The deployment's origin, its base URL without /v1; the default is a local paddock server.")))})
	doc.set("security", []any{newObj().set("bearer", []any{})})
	var tags []any
	for _, sd := range m.services {
		tags = append(tags, describe(newObj().set("name", string(sd.Name())), comment(sd)))
	}
	doc.set("tags", tags)
	paths := newObj()
	for _, op := range m.ops {
		item, ok := paths.get(op.path)
		if !ok {
			item = newObj()
			paths.set(op.path, item)
		}
		o, err := m.operationObject(op)
		if err != nil {
			return nil, err
		}
		item.(*obj).set(op.verb, o)
	}
	doc.set("paths", paths)
	components := newObj()
	components.set("securitySchemes", newObj().
		set("bearer", newObj().
			set("type", "http").
			set("scheme", "bearer").
			set("description", "A deployment credential, or a client token. What a deployment credential may do is the deployment's auth plugin's decision.")).
		set("credential", newObj().
			set("type", "http").
			set("scheme", "bearer").
			set("description", "A deployment credential. What it may do is the deployment's auth plugin's decision.")))
	keyParam := func(text string) *obj {
		return newObj().
			set("name", "Idempotency-Key").
			set("in", "header").
			set("required", false).
			set("description", "1 to 255 printable ASCII characters, one per operation, sent again on every retry of it. "+text).
			set("schema", newObj().set("type", "string").set("minLength", 1).set("maxLength", 255))
	}
	components.set("parameters", newObj().
		set("PaddockAuthor", newObj().
			set("name", "Paddock-Author").
			set("in", "header").
			set("required", false).
			set("description", `The person a deployment credential's write is made for, as one JSON object {"id": string, "name"?: string} with every character outside printable ASCII escaped as \uXXXX. id is 1 to 200 bytes and name at most 200 bytes. The write is recorded with the user actor {kind: "user", id, name}, and the deployment's auth plugin decides whether the credential may write as this author. Without it, the write is recorded with the credential's service actor. A malformed value is 400 invalid_request, and so is the header on a request with a client token, whose writes are its own author's.`).
			set("schema", newObj().set("type", "string"))).
		set("IdempotencyKey", keyParam("A retry replays the stored result while it is kept, 24 hours by default.")).
		set("IdempotencyKeyNoReceipt", keyParam("Accepted, but this route stores no receipt and a retry is carried out again: an exec runs once per request, a file write replaces the whole file, opening a terminal is idempotent by its id, a retried token create makes a second one, and a retried delete of a file or a terminal answers 404 once the first attempt deleted it.")))
	components.set("headers", newObj().
		set("RequestId", newObj().set("description", "The request's id.").set("schema", newObj().set("type", "string"))).
		set("IdempotentReplayed", newObj().set("description", "true when the response is a stored result replayed for a retry.").set("schema", newObj().set("type", "string").set("const", "true"))).
		set("ContentRange", newObj().set("description", "The range of the bytes and the file's size, such as bytes 0-1023/4096.").set("schema", newObj().set("type", "string"))))
	components.set("responses", newObj().set("Error", newObj().
		set("description", "The error.").
		set("headers", requestIDHeaders(true)).
		set("content", jsonContent(componentRef(m.message(publicPackage+".ErrorResponse"))))))
	schemas := newObj()
	for _, md := range m.components {
		if err := m.schemas(schemas, componentRef, openAPIDialect, md); err != nil {
			return nil, err
		}
	}
	sortObj(schemas)
	components.set("schemas", schemas)
	doc.set("components", components)
	return doc, nil
}

func sortObj(o *obj) {
	slices.Sort(o.keys)
}

func jsonContent(ref string) *obj {
	return newObj().set("application/json", newObj().set("schema", newObj().set("$ref", ref)))
}

func binarySchema() *obj {
	return newObj().set("type", "string").set("format", "binary")
}

func (m *model) operationObject(op *operation) (*obj, error) {
	md := op.method
	o := newObj().set("operationId", lowerFirst(string(md.Name())))
	o.set("tags", []any{string(md.Parent().Name())})
	text := operationText(md)
	if op.stream != nil {
		text += " " + operationText(op.stream)
	}
	summary, _, _ := strings.Cut(text, ". ")
	o.set("summary", strings.TrimSuffix(summary, "."))
	o.set("description", text)
	if op.text["grant"] == "" {
		o.set("security", []any{newObj().set("credential", []any{})})
	}
	var params []any
	if op.verb != "get" {
		params = append(params, newObj().set("$ref", "#/components/parameters/PaddockAuthor"))
	}
	switch {
	case op.stored():
		params = append(params, newObj().set("$ref", "#/components/parameters/IdempotencyKey"))
	case op.verb != "get" && !op.route["by_message_id"]:
		params = append(params, newObj().set("$ref", "#/components/parameters/IdempotencyKeyNoReceipt"))
	}
	input := md.Input()
	for _, name := range op.pathFields {
		p := newObj().set("name", paramName(input, name)).set("in", "path").set("required", true)
		schema := newObj().set("type", "string")
		if fd := input.Fields().ByName(protoreflect.Name(name)); fd != nil {
			s, err := m.single(componentRef, fd)
			if err != nil {
				return nil, err
			}
			schema = s
			describe(p, comment(fd))
		}
		params = append(params, p.set("schema", schema))
	}
	if !md.IsStreamingClient() {
		for _, fd := range op.queryFields() {
			if fd.IsMap() && fd.MapKey().Kind() == protoreflect.StringKind && fd.MapValue().Kind() == protoreflect.StringKind {
				p := newObj().set("name", fd.JSONName()).set("in", "query").set("required", false).set("style", "deepObject").set("explode", true)
				params = append(params, describe(p, comment(fd)).set("schema", newObj().set("type", "object").set("additionalProperties", newObj().set("type", "string"))))
				continue
			}
			if fd.IsMap() && fd.MapKey().Kind() == protoreflect.StringKind && fd.MapValue().Kind() == protoreflect.MessageKind {
				forms := []any{newObj().set("type", "string")}
				for _, f := range each(fd.MapValue().Message().Fields()) {
					s, err := m.single(componentRef, f)
					if err != nil {
						return nil, err
					}
					if f.Kind() == protoreflect.BoolKind {
						s.set("const", true)
					}
					forms = append(forms, newObj().set("type", "object").set("required", []any{f.JSONName()}).
						set("properties", newObj().set(f.JSONName(), describe(s, comment(f)))).set("additionalProperties", false))
				}
				p := newObj().set("name", fd.JSONName()).set("in", "query").set("required", false).set("style", "deepObject").set("explode", true)
				params = append(params, describe(p, comment(fd)).set("schema", newObj().set("type", "object").set("additionalProperties", newObj().set("oneOf", forms))))
				continue
			}
			if fd.IsList() && fd.Kind() == protoreflect.StringKind {
				p := newObj().set("name", fd.JSONName()).set("in", "query").set("required", false).set("style", "form").set("explode", true)
				params = append(params, describe(p, comment(fd)).set("schema", newObj().set("type", "array").set("items", newObj().set("type", "string"))))
				continue
			}
			if fd.IsList() || fd.IsMap() || fd.Kind() == protoreflect.MessageKind && !flag(fd.Message(), "scalar") {
				return nil, fmt.Errorf("%s: query parameter %s is not a scalar", md.FullName(), fd.Name())
			}
			s, err := m.single(componentRef, fd)
			if err != nil {
				return nil, err
			}
			params = append(params, describe(newObj().set("name", fd.JSONName()).set("in", "query").set("required", false), comment(fd)).set("schema", s))
		}
	}
	if len(params) > 0 {
		o.set("parameters", params)
	}
	body, err := m.requestBody(op)
	if err != nil {
		return nil, err
	}
	if body != nil {
		o.set("requestBody", body)
	}
	responses, err := m.responses(op)
	if err != nil {
		return nil, err
	}
	o.set("responses", responses)
	return o, nil
}

func (m *model) requestBody(op *operation) (*obj, error) {
	md := op.method
	input := md.Input()
	switch op.body {
	case "":
		return nil, nil
	case "*":
		fields := each(input.Fields())
		if !slices.ContainsFunc(fields, func(fd protoreflect.FieldDescriptor) bool { return fd.Kind() == protoreflect.BytesKind && !fd.IsMap() }) {
			if len(op.pathFields) > 0 {
				return nil, fmt.Errorf("%s: body \"*\" with path parameters needs a body field", md.FullName())
			}
			return newObj().set("required", true).set("content", jsonContent(componentRef(input))), nil
		}
		props := newObj()
		var required []any
		for _, fd := range fields {
			if slices.Contains(op.pathFields, string(fd.Name())) {
				continue
			}
			var s *obj
			if fd.Kind() == protoreflect.BytesKind && !fd.IsList() && !fd.IsMap() {
				s = binarySchema()
				required = append(required, fd.JSONName())
			} else {
				var err error
				if s, err = m.fieldSchema(componentRef, fd); err != nil {
					return nil, err
				}
			}
			props.set(fd.JSONName(), describe(newObj(), comment(fd)).set("allOf", []any{s}))
		}
		schema := newObj().set("type", "object").set("required", required).set("properties", props)
		return newObj().set("required", true).set("content", newObj().set("multipart/form-data", newObj().set("schema", schema))), nil
	}
	fd := input.Fields().ByName(protoreflect.Name(op.body))
	if fd == nil || fd.Kind() != protoreflect.MessageKind || fd.IsList() || fd.IsMap() {
		return nil, fmt.Errorf("%s: body %q is not a message field", md.FullName(), op.body)
	}
	if fd.Message().FullName() == httpBodyName {
		return describe(newObj(), comment(fd)).set("required", true).set("content", newObj().set("*/*", newObj().set("schema", binarySchema()))), nil
	}
	return newObj().set("required", !op.route["optional_body"]).set("content", jsonContent(componentRef(fd.Message()))), nil
}

func requestIDHeaders(replayed bool) *obj {
	h := newObj().set("Request-Id", newObj().set("$ref", "#/components/headers/RequestId"))
	if replayed {
		h.set("Idempotent-Replayed", newObj().set("$ref", "#/components/headers/IdempotentReplayed"))
	}
	return h
}

func (m *model) responses(op *operation) (*obj, error) {
	md := op.method
	write := op.stored()
	out := newObj()
	output := md.Output()
	switch {
	case md.IsStreamingClient():
		ws := newObj()
		for _, side := range []struct {
			name string
			md   protoreflect.MessageDescriptor
		}{{"client", md.Input()}, {"server", md.Output()}} {
			frames, err := m.frames(side.md)
			if err != nil {
				return nil, err
			}
			ws.set(side.name, frames)
		}
		out.set("101", newObj().
			set("description", "Switching Protocols: the WebSocket. Binary frames carry bytes; the other frames are JSON text frames.").
			set("headers", requestIDHeaders(false)).
			set("x-paddock-websocket", ws))
	case md.IsStreamingServer():
		sse, err := m.sseContent(output)
		if err != nil {
			return nil, err
		}
		out.set("200", newObj().set("description", "A server-sent event stream.").set("headers", requestIDHeaders(false)).set("content", sse))
	case output.FullName() == emptyName:
		code, text := "202", "Accepted"
		if op.verb == "delete" {
			code, text = "204", "No Content"
		}
		out.set(code, newObj().set("description", text).set("headers", requestIDHeaders(write)))
	case output.FullName() == httpBodyName:
		out.set("200", newObj().set("description", "The bytes.").set("headers", requestIDHeaders(false)).
			set("content", newObj().set("*/*", newObj().set("schema", binarySchema()))))
		if op.verb == "get" {
			ranged := requestIDHeaders(false).set("Content-Range", newObj().set("$ref", "#/components/headers/ContentRange"))
			out.set("206", newObj().set("description", "The bytes of the Range header's range.").set("headers", ranged).
				set("content", newObj().set("*/*", newObj().set("schema", binarySchema()))))
			out.set("416", newObj().set("description", "The Range header's range is outside the file.").set("headers", ranged).
				set("content", jsonContent("#/components/schemas/ErrorResponse")))
		}
	default:
		content := jsonContent(componentRef(output))
		if op.route["nullable_response"] {
			content = newObj().set("application/json", newObj().set("schema", newObj().
				set("anyOf", []any{newObj().set("$ref", componentRef(output)), newObj().set("type", "null")})))
		}
		if op.stream != nil {
			sse, err := m.sseContent(op.stream.Output())
			if err != nil {
				return nil, err
			}
			for _, k := range sse.keys {
				content.set(k, sse.vals[k])
			}
		}
		out.set("200", newObj().set("description", "OK").set("headers", requestIDHeaders(write)).set("content", content))
	}
	out.set("default", newObj().set("$ref", "#/components/responses/Error"))
	return out, nil
}

func (m *model) frames(md protoreflect.MessageDescriptor) (*obj, error) {
	if !m.isFrame(md) && option(md, "union_tag") == "" {
		return nil, fmt.Errorf("%s is not a frame: a message with one oneof", md.FullName())
	}
	out := newObj()
	for _, fd := range casesOf(md) {
		var s *obj
		if fd.Kind() == protoreflect.BytesKind {
			s = binarySchema()
		} else {
			var err error
			if s, err = m.single(componentRef, fd); err != nil {
				return nil, err
			}
		}
		if text := comment(fd); text != "" {
			s = newObj().set("description", text).set("allOf", []any{s})
		}
		out.set(fd.JSONName(), s)
	}
	return out, nil
}

func (m *model) sseContent(md protoreflect.MessageDescriptor) (*obj, error) {
	frames, err := m.frames(md)
	if err != nil {
		return nil, err
	}
	var refs []any
	seen := map[string]bool{}
	for _, k := range frames.keys {
		s := frames.vals[k].(*obj)
		if all, ok := s.get("allOf"); ok {
			s = all.([]any)[0].(*obj)
		}
		r, _ := s.get("$ref")
		if !seen[r.(string)] {
			seen[r.(string)] = true
			refs = append(refs, newObj().set("$ref", r))
		}
	}
	schema := newObj().
		set("description", "Each SSE frame's event field names its case in x-paddock-events, and its data is that case's JSON.").
		set("anyOf", refs).
		set("x-paddock-events", frames)
	return newObj().set("text/event-stream", newObj().set("schema", schema)), nil
}

func operationText(md protoreflect.MethodDescriptor) string {
	text := comment(md)
	rest, ok := strings.CutPrefix(text, string(md.Name())+" ")
	if !ok || rest == "" {
		return text
	}
	return strings.ToUpper(rest[:1]) + rest[1:]
}
