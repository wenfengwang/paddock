// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestAWriteResponseIncludesItsOwnAppend(t *testing.T) {
	for _, n := range []int{1, 50} {
		e := newEnv(t)
		e.createAgent(false)
		s := e.session(`{}`)
		e.startTurn(s, "trn_1")
		e.want(e.do("GET", "/v1/sessions/"+s+"/view", ""), 200, "")
		for i := range n {
			e.childEvent(s, "main", ptr("trn_1"), "message.created", fmt.Sprintf(`{"state":"complete","message":{"id":"msg_%d","kind":"assistant.text","text":"hi","replyTo":null,"metadata":{}}}`, i))
		}
		write := e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"n":"1"}}`, idem("k-lag"))
		e.want(write, 200, "")
		replay := e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"n":"1"}}`, idem("k-lag"))
		e.want(replay, 200, "")
		read := e.do("GET", "/v1/sessions/"+s, "")
		e.want(read, 200, "")
		for _, r := range []resp{write, replay} {
			if a, b := summaryJSON(t, r.body["summary"]), summaryJSON(t, read.body["summary"]); a != b {
				t.Fatalf("%d messages: the write answered %s, a read %s", n, a, b)
			}
			if r.body["metadata"].(map[string]any)["n"] != "1" {
				t.Fatalf("%d messages: the write's response misses the write: %v", n, r.body["metadata"])
			}
		}
		view := e.do("GET", "/v1/sessions/"+s+"/view?turns=50", "")
		e.want(view, 200, "")
		e.refold()
		rebuilt := e.do("GET", "/v1/sessions/"+s+"/view?turns=50", "")
		e.want(rebuilt, 200, "")
		delete(view.body, "cursor")
		delete(rebuilt.body, "cursor")
		a, _ := json.Marshal(view.body)
		b, _ := json.Marshal(rebuilt.body)
		if string(a) != string(b) {
			t.Fatalf("%d messages: the view after the write differs from a rebuild", n)
		}
	}
}

func TestAWatchTailCatchesUpABurstAndStaysOpen(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_1")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	for next(t, ch).event != "synced" {
	}
	e.seedMessages(s, "main", "trn_1", 2500, 20)
	e.endTurn(s, "trn_1")
	snapshot := false
	for {
		f := next(t, ch)
		if f.event == "snapshot" {
			snapshot = true
		}
		if tr, ok := f.data["turn"].(map[string]any); ok && tr["id"] == "trn_1" && tr["state"] == "completed" {
			break
		}
		if ses, ok := f.data["session"].(map[string]any); ok {
			if lt, _ := ses["summary"].(map[string]any)["lastTurn"].(map[string]any); lt["id"] == "trn_1" && lt["state"] == "completed" {
				break
			}
		}
	}
	if !snapshot {
		t.Fatal("a burst of more than 500 changed rows sent no snapshot")
	}
	e.startTurn(s, "trn_2")
	for {
		if tr, ok := next(t, ch).data["turn"].(map[string]any); ok && tr["id"] == "trn_2" {
			return
		}
	}
}

func TestAResumeOnAnotherReplicaMissesNothing(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_1")
	other := newEnvOn(t, e)
	ctx, cancel := context.WithCancel(e.ctx)
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	var cursor string
	for f := next(t, ch); ; f = next(t, ch) {
		if f.event == "synced" {
			cursor = f.id
			break
		}
	}
	cancel()
	e.endTurn(s, "trn_1")
	ctx, cancel = context.WithCancel(e.ctx)
	defer cancel()
	ch, _ = other.stream(ctx, "/v1/sessions/"+s+"/watch?since="+url.QueryEscape(cursor))
	for f := next(t, ch); f.event != "synced"; f = next(t, ch) {
		if tr, ok := f.data["turn"].(map[string]any); ok && tr["id"] == "trn_1" && tr["state"] == "completed" {
			return
		}
	}
	t.Fatal("the resume on another replica missed the turn's end")
}

func pct(ds []time.Duration, q float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[int(q*float64(len(s)-1))]
}

func TestABurstOfAgentEventsFailsNoRead(t *testing.T) {
	newEnv(t, 64).burst(t, 100, 25)
}

func (e *env) burst(t *testing.T, sessionCount, events int) {
	e.createAgent(false)
	var sessions []string
	for i := range sessionCount {
		s := e.session(`{}`)
		e.startTurn(s, fmt.Sprintf("trn_%d", i))
		sessions = append(sessions, s)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	var watches []<-chan sseFrame
	for _, s := range sessions[:5] {
		ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
		for next(t, ch).event != "synced" {
		}
		watches = append(watches, ch)
	}
	agentWatch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	for next(t, agentWatch).event != "synced" {
	}
	var mu sync.Mutex
	var took []time.Duration
	byKind := map[int][]time.Duration{}
	var bad []string
	stop := make(chan struct{})
	var wg sync.WaitGroup
	paths := func(i int) string {
		s := sessions[(i*37)%len(sessions)]
		switch i % 4 {
		case 0:
			return "/v1/sessions/" + s + "/view"
		case 1:
			return "/v1/sessions/" + s + "/history"
		case 2:
			return "/v1/agents/" + e.agent + "/sessions"
		}
		return "/v1/sessions/" + s
	}
	for r := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := r; ; i += 6 {
				select {
				case <-stop:
					return
				default:
				}
				start := time.Now()
				resp := e.do("GET", paths(i), "")
				mu.Lock()
				took = append(took, time.Since(start))
				byKind[i%4] = append(byKind[i%4], time.Since(start))
				if resp.status != 200 {
					bad = append(bad, fmt.Sprintf("%s: %d %s", paths(i), resp.status, resp.raw))
				}
				mu.Unlock()
			}
		}()
	}
	for _, ch := range append(watches, agentWatch) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case f, ok := <-ch:
					if !ok || f.event == "end" || f.event == "error" {
						mu.Lock()
						bad = append(bad, fmt.Sprintf("a watch ended: %v %v", ok, f))
						mu.Unlock()
						return
					}
				}
			}
		}()
	}
	for i := range events {
		e.agentEvent("agent.metadata.updated", fmt.Sprintf(`{"changes":{"burst":{"to":"%d"}}}`, i))
	}
	time.Sleep(500 * time.Millisecond)
	close(stop)
	cancel()
	wg.Wait()
	t.Logf("burst of %d agent events x %d sessions: %d reads p50 %s p99 %s max %s",
		events, sessionCount, len(took), pct(took, 0.5), pct(took, 0.99), pct(took, 1))
	for k, name := range []string{"view", "history", "agent list", "session"} {
		t.Logf("  %s: n=%d p50 %s p99 %s max %s", name, len(byKind[k]), pct(byKind[k], 0.5), pct(byKind[k], 0.99), pct(byKind[k], 1))
	}
	if len(bad) > 0 {
		t.Fatalf("%d readers failed during the burst, first: %s", len(bad), bad[0])
	}
}
