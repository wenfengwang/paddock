// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type wireRequest struct {
	JSONRPC string
	ID      json.RawMessage
	Method  string
	Params  struct {
		Name, ProtocolVersion, Cursor      string
		Arguments, Capabilities, RequestID json.RawMessage
		ClientInfo                         struct{ Name, Version string }
	}
}

func readRequest(t *testing.T, r *http.Request) wireRequest {
	t.Helper()
	var req wireRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Error(err)
	}
	if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" ||
		!strings.Contains(r.Header.Get("Accept"), "text/event-stream") || req.JSONRPC != "2.0" ||
		(req.Method == "notifications/initialized") != (req.ID == nil) {
		t.Errorf("invalid %s request", req.Method)
	}
	return req
}

const (
	initResult = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"test","version":"1"}}`
	listResult = `{"tools":[{"name":"send","description":"Send a message","inputSchema":{"type":"object","properties":{"payload":{"type":"object"}},"required":["payload"]}}]}`
)

func TestHTTPBearerToken(t *testing.T) {
	const token = "session-secret"
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp/session" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("wrong endpoint or missing authorization")
		}
		req := readRequest(t, r)
		result := ""
		switch step.Add(1) {
		case 1:
			if req.Method != "initialize" || req.Params.ProtocolVersion == "" || req.Params.Capabilities == nil || req.Params.ClientInfo.Name == "" || req.Params.ClientInfo.Version == "" {
				t.Error("invalid initialization")
			}
			result = initResult
		case 2:
			if req.Method != "notifications/initialized" {
				t.Error("missing initialization notification")
			}
			w.WriteHeader(http.StatusAccepted)
			return
		case 3:
			if req.Method != "tools/list" {
				t.Error("missing tool discovery")
			}
			result = listResult
		case 4:
			if req.Method != "tools/call" || req.Params.Name != "send" || string(req.Params.Arguments) != `{"payload":{"n":9007199254740993}}` {
				t.Error("call changed on the wire")
			}
			result = `{"content":[{"type":"text","text":"{\"messageId\":\"m1\"}"}],"structuredContent":{"messageId":"m1"}}`
		case 5:
			result = `{"isError":true,"content":[{"type":"text","text":"invalid_arguments: missing payload ` + token + `"}]}`
		case 6:
			result = `{"content":[{"type":"text","text":"received ` + token + `"}]}`
		default:
			t.Error("unexpected request")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	defer srv.Close()
	server := Server{Name: "mail", Kind: "http", URL: srv.URL + "/mcp/session", Token: token}
	c := Open(t.Context(), []Server{server}, t.TempDir(), nil)
	defer c.Close()
	s := c.Servers()
	if len(s) != 1 || s[0].Name != "mail" || s[0].Kind != "http" || s[0].State != "loaded" || s[0].Error != "" || !slices.Equal(s[0].Tools, []string{"send"}) {
		t.Fatal("missing tool server")
	}
	if data, err := json.Marshal([]any{server, s, c.Definitions()}); err != nil || bytes.Contains(data, []byte(token)) {
		t.Fatal("unsafe server metadata")
	}
	s[0].Name, s[0].Tools[0] = "other", "changed"
	if next := c.Servers()[0]; next.Name != "mail" || next.Tools[0] != "send" {
		t.Fatal("another thread changed the shared MCP status")
	}
	defs := c.Definitions()
	if len(defs) != 1 || defs[0].Name != "mcp__mail__send" || defs[0].Description != "Send a message" {
		t.Fatal("missing MCP tool definition")
	}
	def := defs[0]
	var params struct{ Required []string }
	if json.Unmarshal(def.Parameters, &params) != nil || !slices.Equal(params.Required, []string{"payload"}) {
		t.Fatal("missing MCP input schema")
	}
	out, err := c.Run(t.Context(), def.Name, json.RawMessage(`{"payload":{"n":9007199254740993}}`))
	if err != nil || out != `{"messageId":"m1"}` {
		t.Fatalf("send: %s, %v", out, err)
	}
	if _, err := c.Run(t.Context(), def.Name, json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "invalid_arguments") || strings.Contains(err.Error(), token) {
		t.Fatal("missing or unsafe tool error")
	}
	if out, err := c.Run(t.Context(), def.Name, json.RawMessage(`{}`)); err != nil || out != "received [redacted]" {
		t.Fatal("missing or unsafe tool result")
	}
	if _, err := c.Run(t.Context(), "mcp__mail__unknown", nil); err == nil {
		t.Fatal("accepted a tool that was not discovered")
	}
}

func TestStreamableHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Project") != "project" || r.Header.Get("Authorization") != "" {
			t.Error("wrong server credentials")
		}
		req := readRequest(t, r)
		if req.Method != "initialize" && (r.Header.Get("Mcp-Session-Id") != "sid" || r.Header.Get("MCP-Protocol-Version") != "2025-06-18") {
			t.Error("lost negotiated session or version")
		}
		var result string
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sid")
			result = initResult
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			switch req.Params.Cursor {
			case "":
				result = `{"tools":[],"nextCursor":"page2"}`
			case "page2":
				result = listResult
			default:
				t.Error("wrong cursor")
			}
		case "tools/call":
			result = `{"structuredContent":{"ok":true}}`
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		fmt.Fprint(w, ": keepalive\n\nid: 1\ndata: \n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\ndata: \"result\":%s}\n\n", req.ID, result)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	c := Open(ctx, []Server{{Name: "remote", Kind: "http", URL: srv.URL, Headers: map[string]string{"X-Project": "project"}}}, t.TempDir(), nil)
	defer c.Close()
	out, err := c.Run(ctx, "mcp__remote__send", json.RawMessage(`{}`))
	if err != nil || out != `{"ok":true}` {
		t.Fatalf("structured result: %s, %v", out, err)
	}
}

// What a server may ask, and what it is answered.
var asked = [][2]string{
	{`{"jsonrpc":"2.0","id":"ping-1","method":"ping"}`, `{"jsonrpc":"2.0","id":"ping-1","result":{}}`},
	{`{"jsonrpc":"2.0","id":9007199254740993,"method":"ping"}`, `{"jsonrpc":"2.0","id":9007199254740993,"result":{}}`},
	{`{"jsonrpc":"2.0","id":0,"method":"roots/list"}`, `{"jsonrpc":"2.0","id":0,"error":{"code":-32601,"message":"method not found: roots/list"}}`},
}

func TestAServerAsks(t *testing.T) {
	answers := make(chan string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req wireRequest
		body, err := io.ReadAll(r.Body)
		if err = cmp.Or(err, json.Unmarshal(body, &req)); err != nil {
			t.Error(err)
		}
		result := map[string]string{"initialize": initResult, "tools/list": listResult}[req.Method]
		if result == "" {
			w.WriteHeader(http.StatusAccepted)
			if req.Method == "" {
				answers <- string(body)
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ask := range asked {
			if req.Method != "tools/list" {
				break
			}
			fmt.Fprintf(w, "data: %s\n\n", ask[0])
			w.(http.Flusher).Flush()
			select {
			case got := <-answers:
				if got != ask[1] {
					t.Errorf("%s is answered with %s, want %s", ask[0], got, ask[1])
				}
			case <-r.Context().Done():
				t.Errorf("%s has no answer", ask[0])
				return
			}
		}
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}\n\n", req.ID, result)
	}))
	defer srv.Close()
	c := Open(t.Context(), []Server{{Name: "remote", Kind: "http", URL: srv.URL},
		{Name: "local", Kind: "stdio", Command: os.Args[0], Args: peerArgs("asks")}}, t.TempDir(), nil)
	defer c.Close()
	for _, s := range c.Servers() {
		if s.State != "loaded" {
			t.Errorf("the server %s is %s: %s", s.Name, s.State, s.Error)
		}
	}
}

func TestHTTPCallFailures(t *testing.T) {
	const token = "session-secret"
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	call, stop := context.WithCancel(ctx)
	defer stop()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := readRequest(t, r)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, initResult)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, listResult)
		case "tools/call":
			switch n.Add(1) {
			case 1:
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"refused %s"}}`, req.ID, token)
			case 2:
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":"wrong","result":{"content":[]}}`)
			case 3:
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":null}`, req.ID)
			case 4:
				stop()
				select {
				case <-r.Context().Done():
				case <-ctx.Done():
					t.Error("tool request was not canceled")
				}
			default:
				t.Error("unexpected retry")
			}
		}
	}))
	defer srv.Close()
	c := Open(ctx, []Server{{Name: "mail", Kind: "http", URL: srv.URL, Token: token}}, t.TempDir(), nil)
	defer c.Close()
	for _, kind := range []string{"RPC error", "wrong id", "null result"} {
		if _, err := c.Run(ctx, "mcp__mail__send", json.RawMessage(`{}`)); err == nil || strings.Contains(err.Error(), token) {
			t.Errorf("missing or unsafe error for %s", kind)
		}
	}
	if _, err := c.Run(call, "mcp__mail__send", json.RawMessage(`{}`)); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled tool: %v", err)
	}
}

func TestFailedServersAreIsolated(t *testing.T) {
	const token = "private-token"
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("followed a redirect with credentials")
	}))
	defer sink.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, sink.URL, http.StatusTemporaryRedirect)
		case "/rpc":
			req := readRequest(t, r)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"%s %s %s"}}`, req.ID, r.Header.Get("Authorization"), r.Header.Get("X-Key"), r.URL.RawQuery)
		case "/echo":
			req := readRequest(t, r)
			result := initResult
			switch req.Method {
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
				return
			case "tools/list":
				result = strings.Replace(listResult, `"send"`, `"send-`+token+`"`, 1)
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
		default:
			http.Error(w, token, http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	servers := []Server{
		{Name: "redirect", Kind: "http", URL: srv.URL + "/redirect", Token: token},
		{Name: "denied", Kind: "http", URL: srv.URL},
		{Name: "broken", Kind: "stdio", Command: t.TempDir() + "/missing-credential", Args: []string{"arg-credential"}, Env: map[string]string{"KEY": "env-credential"}},
		{Name: "rpc", Kind: "http", URL: srv.URL + "/rpc?key=url-credential", Headers: map[string]string{"X-Key": "header-credential"}, Token: token},
		{Name: "echo", Kind: "http", URL: srv.URL + "/echo", Headers: map[string]string{"Authorization": "Bearer " + token}},
	}
	c := Open(t.Context(), servers, t.TempDir(), nil)
	defer c.Close()
	statuses := c.Servers()
	if len(statuses) != len(servers) || len(c.Definitions()) != 0 {
		t.Fatal("unexpected servers or definitions")
	}
	for i, s := range statuses {
		if s.Name != servers[i].Name || s.Kind != servers[i].Kind || s.State != "failed" || s.Error == "" || len(s.Tools) != 0 {
			t.Fatalf("incorrect failure status at index %d", i)
		}
	}
	if data, err := json.Marshal(statuses); err != nil || bytes.Contains(data, []byte("credential")) || bytes.Contains(data, []byte(token)) {
		t.Fatal("server statuses exposed private configuration")
	}
}
