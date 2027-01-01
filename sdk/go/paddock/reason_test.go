// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"encoding/json"
	"testing"
)

func TestReasonByState(t *testing.T) {
	var killed, failed Turn
	if err := json.Unmarshal([]byte(`{"state":"killed","reason":"not_running"}`), &killed); err != nil {
		t.Fatal(err)
	}
	if r, ok := killed.KilledReason(); !ok || r != KilledReasonNotRunning {
		t.Errorf("killed: %q, %v", r, ok)
	}
	if _, ok := killed.UnknownReason(); ok {
		t.Error("a killed turn has an unknown reason")
	}
	if err := json.Unmarshal([]byte(`{"state":"failed","reason":"rate_limited"}`), &failed); err != nil {
		t.Fatal(err)
	}
	if _, ok := failed.KilledReason(); ok || *failed.Reason != "rate_limited" {
		t.Errorf("failed: %v", failed.Reason)
	}
	if r, ok := failed.ErrorType(); !ok || r != ErrorTypeRateLimited {
		t.Errorf("failed: %q, %v", r, ok)
	}
	if _, ok := failed.InterruptedReason(); ok {
		t.Error("a failed turn has an interrupted reason")
	}
	var interrupted SessionLastTurn
	if err := json.Unmarshal([]byte(`{"state":"interrupted","reason":"cold_boot"}`), &interrupted); err != nil {
		t.Fatal(err)
	}
	if r, ok := interrupted.InterruptedReason(); !ok || r != InterruptedReasonColdBoot {
		t.Errorf("interrupted: %q, %v", r, ok)
	}
	if _, ok := interrupted.ErrorType(); ok {
		t.Error("an interrupted turn has an error type")
	}
	r := string(UnknownReasonSandboxAsleep)
	if v, ok := (Thread{State: ThreadStateUnknown, Reason: &r}).UnknownReason(); !ok || v != UnknownReasonSandboxAsleep {
		t.Errorf("thread: %q, %v", v, ok)
	}
	if v, ok := (Task{State: TaskStateUnknown, Reason: &r}).UnknownReason(); !ok || v != UnknownReasonSandboxAsleep {
		t.Errorf("task: %q, %v", v, ok)
	}
	if _, ok := (TurnHead{State: TurnHeadStateRunning}).UnknownReason(); ok {
		t.Error("a running turn has an unknown reason")
	}
}
