// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

type watchFrame struct {
	event string
	data  map[string]any
}

func (e *env) watch(ctx context.Context, path string) <-chan watchFrame {
	e.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.cred)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		e.t.Fatalf("watch %s: %d", path, res.StatusCode)
	}
	ch := make(chan watchFrame, 64)
	go func() {
		defer res.Body.Close()
		defer close(ch)
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var f watchFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				f.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &f.data)
			case line == "" && f.event != "":
				select {
				case ch <- f:
				case <-ctx.Done():
					return
				}
				f = watchFrame{}
			}
		}
	}()
	return ch
}

func TestAgentWatchPushesUnloggedChangesAtOnce(t *testing.T) {
	e := newEnv(t)
	id := e.createAgent(map[string]any{})["id"].(string)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch := e.watch(ctx, "/v1/agents/"+id+"/watch")
	for f := range ch {
		if f.event == "synced" {
			break
		}
	}
	sbp := e.createSandboxProvider("", e.project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_k", "image": "t"}})["id"].(string)
	for _, tc := range []struct {
		name string
		body map[string]any
		want func(a map[string]any) bool
	}{
		{"sandboxProvider", map[string]any{"sandboxProvider": sbp}, func(a map[string]any) bool { return a["sandboxProvider"] == sbp }},
		{"idleSleepSeconds", map[string]any{"idleSleepSeconds": 1800}, func(a map[string]any) bool { return a["idleSleepSeconds"] == float64(1800) }},
		{"selfEdit", map[string]any{"selfEdit": false}, func(a map[string]any) bool { return a["selfEdit"] == false }},
	} {
		e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + id, body: tc.body}), 200, "")
		deadline := time.After(wait)
	change:
		for {
			select {
			case f, ok := <-ch:
				if !ok {
					t.Fatal("the watch ended")
				}
				if f.event == "agent" && tc.want(f.data["agent"].(map[string]any)) {
					break change
				}
			case <-deadline:
				t.Fatalf("no agent frame of the %s change", tc.name)
			}
		}
	}
}

func TestAgentWatchPushesACombinedChangeOnce(t *testing.T) {
	e := newEnv(t)
	id := e.createAgent(map[string]any{})["id"].(string)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch := e.watch(ctx, "/v1/agents/"+id+"/watch")
	for f := range ch {
		if f.event == "synced" {
			break
		}
	}
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + id,
		body: map[string]any{"idleSleepSeconds": 1800, "selfEdit": false}}), 200, "")
	pushed := 0
	quiet := time.After(wait)
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatal("the watch ended")
			}
			if f.event != "agent" {
				continue
			}
			pushed++
			quiet = time.After(5 * time.Second)
			a := f.data["agent"].(map[string]any)
			if pushed == 1 && (a["idleSleepSeconds"] != float64(1800) || a["selfEdit"] != false) {
				t.Fatalf("the first agent frame %v, want both changes", a)
			}
			if pushed > 1 {
				t.Fatalf("a combined PATCH pushed %d agent frames, want 1", pushed)
			}
		case <-quiet:
			if pushed != 1 {
				t.Fatalf("a combined PATCH pushed %d agent frames, want 1", pushed)
			}
			return
		}
	}
}
