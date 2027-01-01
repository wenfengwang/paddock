// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
)

func toolEnv(t *testing.T) *env {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.tools = func() net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	e.boot(1)
	return e
}

type mcpReply struct {
	status int
	body   map[string]any
}

func mcpCall(t *testing.T, url, token, method string, params any) mcpReply {
	t.Helper()
	r, err := mcpDo(url, token, method, params)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mcpDo(url, token, method string, params any) (mcpReply, error) {
	msg := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if !strings.HasPrefix(method, "notifications/") {
		msg["id"] = 1
	}
	data, _ := json.Marshal(msg)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return mcpReply{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := mcpReply{status: resp.StatusCode}
	if len(raw) > 0 && resp.Header.Get("Content-Type") == "application/json" {
		if err := json.Unmarshal(raw, &out.body); err != nil {
			return out, fmt.Errorf("decode %s: %w", raw, err)
		}
	}
	return out, nil
}

func toolResult(t *testing.T, r mcpReply) (map[string]any, bool) {
	t.Helper()
	res, ok := r.body["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", r.body)
	}
	isErr, _ := res["isError"].(bool)
	return res, isErr
}

func TestToolServerGivesEachSessionItsEndpoint(t *testing.T) {
	e := toolEnv(t)
	a, _ := e.running("ses_1")
	ts := a.Launch.ToolServer
	if ts == nil || ts.Name != "paddock" || ts.URL != e.d.tools.base+"/mcp/ses_1" || ts.Token != ToolToken([]byte("tool-key"), "ses_1") {
		t.Fatalf("tool server %+v", ts)
	}
	if ToolToken([]byte("tool-key"), "ses_2") == ts.Token || ToolToken([]byte("other"), "ses_1") == ts.Token {
		t.Fatal("tokens are not per session and key")
	}
	init := mcpCall(t, ts.URL, ts.Token, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}})
	res := init.body["result"].(map[string]any)
	if init.status != 200 || res["protocolVersion"] != "2025-06-18" || res["serverInfo"].(map[string]any)["name"] != "paddock" {
		t.Fatalf("initialize %+v", init)
	}
	if r := mcpCall(t, ts.URL, ts.Token, "notifications/initialized", nil); r.status != http.StatusAccepted {
		t.Fatalf("notification answered %d", r.status)
	}
	list := mcpCall(t, ts.URL, ts.Token, "tools/list", nil)
	var names []any
	for _, tool := range list.body["result"].(map[string]any)["tools"].([]any) {
		names = append(names, tool.(map[string]any)["name"])
	}
	if !slices.Equal(names, []any{"session_send", "inbox_rerun"}) {
		t.Fatalf("tools %v", names)
	}
	unknown := mcpCall(t, ts.URL, ts.Token, "tools/call", map[string]any{"name": "other"}).body
	if text := fmt.Sprint(unknown["error"]); !strings.Contains(text, "the paddock server has session_send and inbox_rerun") {
		t.Fatalf("a tool that it does not have: %v", unknown)
	}
	for _, tc := range []struct{ url, token string }{
		{ts.URL, ""},
		{ts.URL, "wrong"},
		{ts.URL, ToolToken([]byte("tool-key"), "ses_2")},
		{strings.Replace(ts.URL, "ses_1", "ses_2", 1), ts.Token},
	} {
		if r := mcpCall(t, tc.url, tc.token, "tools/list", nil); r.status != http.StatusUnauthorized {
			t.Fatalf("%s with token %q answered %d", tc.url, tc.token, r.status)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL, nil)
	req.Header.Set("Authorization", "Bearer "+ts.Token)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %v %v", resp, err)
	}
}

func TestToolServerNeedsAKey(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := New(Config{Tools: ln, User: account.Current()}).Run(context.Background()); !errors.Is(err, errNoToolKey) {
		t.Fatalf("Run with a tool server and no key = %v", err)
	}
}
