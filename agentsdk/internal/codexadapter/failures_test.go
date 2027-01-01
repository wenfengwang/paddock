// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"reflect"
	"testing"

	"go.paddockai.dev/agentsdk/types"
)

// TestInterruptedWithoutStopFails: a main-thread turn Codex interrupts by
// itself, with no StopTurn, fails with its turn.error, or with the
// adapter's account when it has none.
func TestInterruptedWithoutStopFails(t *testing.T) {
	for _, tt := range []struct {
		name, turnError, want string
	}{
		{"no error", `null`, "Codex interrupted the turn without a stop."},
		{"error", `{'message':'a hook cancelled the turn','codexErrorInfo':null}`, "a hook cancelled the turn"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			newScript().started().
				notify("turn/completed", `{'threadId':'thr-main','turn':{'id':'t1','items':[],'status':'interrupted','error':`+tt.turnError+`,'durationMs':5}}`).
				use(t)
			a := open(t, testLaunch(t))
			a.give("m1")
			ended := a.end()
			if why := failure(ended); why == nil || *why != (types.TurnError{Type: types.ErrorHarnessFailed, Message: tt.want}) || ended.Data.(turnEnded).Summary == nil {
				t.Errorf("the turn ended with %+v, %v; want harness_failed with %q", why, ended.Data, tt.want)
			}
		})
	}
}

// TestFailedTurnNeverNamesARetry: a failed turn without turn.error takes
// the turn's last error notification that Codex does not retry, never a
// retry.
func TestFailedTurnNeverNamesARetry(t *testing.T) {
	retry := `{'threadId':'thr-main','turnId':'t1','willRetry':true,'error':{'message':'stream disconnected','codexErrorInfo':{'responseStreamDisconnected':{'httpStatusCode':529}}}}`
	final := `{'threadId':'thr-main','turnId':'t1','willRetry':false,'error':{'message':'exceeded retry limit','codexErrorInfo':{'responseTooManyFailedAttempts':{'httpStatusCode':529}}}}`
	status := 529
	for _, tt := range []struct {
		name  string
		notes []string
		want  types.TurnError
	}{
		{"retries only", []string{retry}, types.TurnError{Type: types.ErrorHarnessFailed, Message: "Codex reported the turn failed without an error."}},
		{"final error", []string{retry, final, retry}, types.TurnError{Type: types.ErrorModelUnavailable, Message: "exceeded retry limit", HTTPStatus: &status}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newScript().started()
			for _, n := range tt.notes {
				s.notify("error", n)
			}
			s.turnCompleted(mainThread, "t1", "failed").use(t)
			a := open(t, testLaunch(t))
			a.give("m1")
			if got := failure(a.end()); !reflect.DeepEqual(got, &tt.want) {
				t.Errorf("the turn failed with %+v, want %+v", got, tt.want)
			}
		})
	}
}
