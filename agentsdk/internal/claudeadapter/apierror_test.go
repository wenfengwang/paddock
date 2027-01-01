// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	"go.paddockai.dev/agentsdk/types"
)

// TestFixtureAPIError replays Claude Code 2.1.352 failing a model call for
// good, recorded against an endpoint that answered with the status: the
// assistant line it marks is_api_error_message is the error alone, typed
// from api_error_status before error, and never the model's text.
func TestFixtureAPIError(t *testing.T) {
	for _, tt := range []struct {
		fixture string
		status  int64
		typ     types.ErrorType
		prefix  string
	}{
		{"api-error-503", 503, types.ErrorModelUnavailable, "API Error: 503 No available accounts"},
		{"api-error-413", 413, types.ErrorContextTooLong, "Request too large (max 32MB)."},
	} {
		t.Run(tt.fixture, func(t *testing.T) {
			e := newEnv(t)
			e.invs = append(e.invs, fakeharness.Invocation{Traffic: fixture(t, tt.fixture)})
			a := e.open(adapter.Launch{})
			if err := a.StartTurn(text("m1", "Say hello.")); err != nil {
				t.Fatal(err)
			}
			ended := a.Wait("the turn's end", mainTurnEnded)
			if failure(ended).Type != tt.typ {
				t.Errorf("the turn ended %+v, want failed with %s", ended, tt.typ)
			}
			var raised []adapter.Event
			for _, ev := range a.All() {
				switch data := ev.Data.(type) {
				case errorRaised:
					raised = append(raised, ev)
				case modelStopped:
					t.Errorf("the API error is not a model message: %+v", data)
				case created:
					if data.Message.Kind == string(types.KindAssistantText) {
						t.Errorf("the API error is also a text: %s", data.Message)
					}
				}
			}
			if len(raised) != 1 {
				t.Fatalf("%d errors raised, want 1: %+v", len(raised), raised)
			}
			r := raised[0].Data.(errorRaised)
			if raised[0].ThreadID != types.MainThreadID || r.Type != string(tt.typ) || r.Retrying || r.HttpStatus == nil || *r.HttpStatus != tt.status ||
				!strings.HasPrefix(r.Message, tt.prefix) {
				t.Errorf("ErrorRaised = %+v, want %s with status %d and the line's text", r, tt.typ, tt.status)
			}
			if !reflect.DeepEqual(errorOf(r), failure(ended)) {
				t.Errorf("the turn failed with %+v, not with the error it raised", failure(ended))
			}
		})
	}
}

// TestWorkflowAgentAPIError reads a workflow agent's transcript holding the
// API error line Claude Code 2.1.352 recorded (isApiErrorMessage,
// apiErrorStatus): it is that agent's error, not its text.
func TestWorkflowAgentAPIError(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"wf1","tool_use_id":"toolu_W","description":"Write the spec","task_type":"local_workflow","workflow_name":"spec","prompt":"export const meta = {}"}`)
	tr.recv(`{"type":"system","subtype":"task_progress","task_id":"wf1","description":"Draft: writer","usage":{"total_tokens":0,"tool_uses":0,"duration_ms":1},"workflow_progress":[` +
		`{"type":"workflow_phase","index":1,"title":"Draft"},` +
		`{"type":"workflow_agent","index":1,"label":"writer","phaseIndex":1,"phaseTitle":"Draft","agentId":"wa1","agentType":"general-purpose","model":"claude-haiku-5-5","state":"start","startedAt":1796535836000,"promptPreview":"write it"}]}`)
	tr.recv(`{"type":"system","subtype":"task_progress","task_id":"wf1","description":"Draft: writer","usage":{"total_tokens":0,"tool_uses":0,"duration_ms":9},"workflow_progress":[` +
		`{"type":"workflow_phase","index":1,"title":"Draft"},` +
		`{"type":"workflow_agent","index":1,"label":"writer","phaseIndex":1,"phaseTitle":"Draft","agentId":"wa1","agentType":"general-purpose","model":"claude-haiku-5-5","state":"error","startedAt":1796535836000,"promptPreview":"write it","durationMs":1000,"error":"API error"}]}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"wf1","patch":{"status":"failed","end_time":1796535859342}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"wf1","tool_use_id":"toolu_W","status":"failed","summary":"Dynamic workflow \"Write the spec\" failed"}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	recorded, err := os.ReadFile(fixture(t, "api-error-503-transcript"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(e.home, "projects", EncodeWorkDir(resolve(e.work)), a.conversation(), "subagents", "workflows", "wf_1")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "agent-wa1.jsonl"), recorded, 0o644)
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the agent's end", on[threadEnded]("wa1"))
	r := a.Wait("the agent's error", on[errorRaised]("wa1")).Data.(errorRaised)
	if r.Type != string(types.ErrorModelUnavailable) || r.HttpStatus == nil || *r.HttpStatus != 503 || r.Retrying ||
		!strings.HasPrefix(r.Message, "API Error: 503 No available accounts") {
		t.Errorf("ErrorRaised = %+v", r)
	}
	failed := a.Wait("the agent's failed turn", func(ev adapter.Event) bool {
		return isFailed(ev) && ev.ThreadID == "wa1"
	})
	if !reflect.DeepEqual(failure(failed), errorOf(r)) {
		t.Errorf("the agent's turn failed with %+v, want its own error line %+v rather than its progress entry's", failure(failed), r)
	}
	for _, ev := range a.All() {
		if m, ok := ev.Data.(created); ok && ev.ThreadID == "wa1" {
			t.Errorf("message on the agent: %s", m.Message)
		}
	}
}
