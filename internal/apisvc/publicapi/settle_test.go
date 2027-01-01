// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/ids"
)

var away = status.Error(codes.Unavailable, "the gateway is restarting")

func (e *forkEnv) listed() (out []string) {
	e.t.Helper()
	r := e.must("GET", "/v1/projects/"+e.project+"/agents", nil, "")
	e.want(r, 200, "")
	for _, a := range r.body["data"].([]any) {
		out = append(out, a.(map[string]any)["id"].(string))
	}
	return out
}

func (e *forkEnv) settle() {
	e.t.Helper()
	if err := e.api.Settle(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

func TestACreateThatWasCutIsFinishedWithoutItsCaller(t *testing.T) {
	e := newForkEnv(t)
	e.gw.answer(away)
	e.want(e.must("POST", "/v1/projects/"+e.project+"/agents", map[string]any{"metadata": map[string]any{"a": 1}}, ""), 503, "disconnected")
	e.gw.answer(nil)
	if e.settle(); len(e.listed()) != 1 {
		t.Fatalf("agents %v: the request had its minute", e.listed())
	}
	e.clock.step(time.Minute)
	e.gw.answer(away)
	e.settle()
	e.gw.answer(nil)
	e.settle()
	e.clock.step(time.Minute)
	e.settle()
	if got := e.listed(); len(got) != 2 {
		t.Fatalf("agents %v, want the new one too", got)
	}
	for _, c := range e.gw.created {
		if !proto.Equal(c, e.gw.created[0]) || c.GetMetadata().AsMap()["a"] != 1.0 {
			t.Fatalf("the gateway was asked for %v, then for %v", e.gw.created[0], c)
		}
	}
	if n := len(e.gw.created); n != 3 {
		t.Fatalf("%d requests to the gateway, want 3", n)
	}
}

func TestACreateWhoseAnswerWasLostIsAnsweredToItsRetry(t *testing.T) {
	e := newForkEnv(t)
	create := func() forkResult {
		return e.must("POST", "/v1/projects/"+e.project+"/agents", map[string]any{"metadata": map[string]any{"a": 1}}, "k1")
	}
	e.gw.fail = 1
	e.want(create(), 503, "disconnected")
	made := create()
	e.want(made, 200, "")
	if again := create(); again.status != 200 || !bytes.Equal(again.raw, made.raw) {
		t.Fatalf("the second retry %d %s, want %s", again.status, again.raw, made.raw)
	}
	if got := e.listed(); len(got) != 2 || !slices.Contains(got, made.body["id"].(string)) || len(e.gw.created) != 1 {
		t.Fatalf("agents %v after %d requests to the gateway, want %v among two", got, len(e.gw.created), made.body["id"])
	}
}

func TestARefusedCreateLeavesNothing(t *testing.T) {
	e := newForkEnv(t)
	id := ids.New("agt")
	body := map[string]any{"id": id, "secrets": map[string]any{"TOKEN": map[string]any{"value": "t0"}}}
	e.gw.answer(away)
	e.want(e.must("POST", "/v1/projects/"+e.project+"/agents", body, ""), 503, "disconnected")
	e.gw.answer(status.Error(codes.InvalidArgument, "refused"))
	e.clock.step(time.Minute)
	e.settle()
	e.wantNothingLeft()
	e.gw.answer(nil)
	if r := e.must("POST", "/v1/projects/"+e.project+"/agents", body, ""); r.status != 200 || r.body["id"] != id {
		t.Fatalf("the refused create holds the id: %d %s", r.status, r.raw)
	}
}

func TestADeleteThatWasCutIsFinishedWithoutItsCaller(t *testing.T) {
	e := newForkEnv(t)
	e.gw.answer(away)
	e.want(e.must("DELETE", "/v1/agents/"+e.source, nil, "k1"), 503, "disconnected")
	e.want(e.must("GET", "/v1/agents/"+e.source, nil, ""), 404, "")
	e.gw.answer(nil)
	e.clock.step(time.Minute)
	e.settle()
	if n := e.count(`SELECT count(*) FROM api_agent_registry WHERE state <> 'deleted'`) + e.count(`SELECT count(*) FROM api_things WHERE kind = 'secret'`); n != 0 {
		t.Fatalf("%d rows of the deleted agent", n)
	}
	e.want(e.must("DELETE", "/v1/agents/"+e.source, nil, "k1"), 204, "")
	e.want(e.must("DELETE", "/v1/agents/"+e.source, nil, "k2"), 404, "")
	e.want(e.must("DELETE", "/v1/agents/"+e.source, nil, ""), 404, "")
	if n := len(e.gw.deleted); n != 2 || !proto.Equal(e.gw.deleted[0], e.gw.deleted[1]) {
		t.Fatalf("the gateway was asked %v", e.gw.deleted)
	}
}
