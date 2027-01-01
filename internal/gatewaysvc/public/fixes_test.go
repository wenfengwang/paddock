// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"testing"
)

func TestAgentSessionWatchPushesSessionsOnAgentConfig(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	for next(t, ch).event != "synced" {
	}
	e.change(`{"model":"claude-opus-5-5"}`)
	for {
		f := next(t, ch)
		if f.event != "session" {
			continue
		}
		ses := f.data["session"].(map[string]any)
		if ses["id"] != s {
			t.Fatalf("a session frame of %v", ses["id"])
		}
		if model := ses["config"].(map[string]any)["model"]; model != "claude-opus-5-5" {
			t.Fatalf("the pushed session runs %v", model)
		}
		break
	}
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":"1"}}`), 200, "")
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":"1"}}`), 200, "")
	sentinel := e.session(`{}`)
	frames := 0
	for {
		f := next(t, ch)
		if f.event != "session" {
			continue
		}
		id := f.data["session"].(map[string]any)["id"]
		if id == sentinel {
			break
		}
		if id == s {
			frames++
		}
	}
	if frames != 1 {
		t.Fatalf("an unchanged session was pushed %d times", frames)
	}
}

func TestSessionWatchCarriesTheSummaryInSessionFrames(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	for next(t, ch).event != "synced" {
	}
	e.startTurn(s, "trn_1")
	for {
		f := next(t, ch)
		if f.event == "summary" {
			t.Fatal("a summary frame")
		}
		if f.event != "session" {
			continue
		}
		if f.data["session"].(map[string]any)["summary"].(map[string]any)["running"] == true {
			return
		}
	}
}

func TestCreateSessionTakesEnabledOnlyEntries(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	off := `{"config":{"mcpServers":{"docs":{"enabled":false}}}`
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", off+`}`), 404, "not_found")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", off+`,"message":{"text":"hi"}}`), 404, "not_found")
	e.change(`{"mcpServers":{"docs":{"kind":"http","url":"https://mcp.example.com/docs"}}}`)
	s := e.session(off + `}`)
	r := e.do("GET", "/v1/sessions/"+s+"/config", "")
	e.want(r, 200, "")
	servers := r.body["session"].(map[string]any)["mcpServers"].([]any)
	if len(servers) != 1 || servers[0].(map[string]any)["name"] != "docs" || servers[0].(map[string]any)["enabled"] != false || len(servers[0].(map[string]any)) != 2 {
		t.Fatalf("the session layer %v", servers)
	}
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"config":{"mcpServers":[{"name":"docs","enabled":false}]}}`), 400, "invalid_request")
}
