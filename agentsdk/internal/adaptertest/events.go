// SPDX-License-Identifier: Apache-2.0

package adaptertest

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/types"
)

// OfType is the data of the events of one kind.
func OfType[T proto.Message](events []adapter.Event) []T {
	var out []T
	for _, ev := range events {
		if data, ok := ev.Data.(T); ok {
			out = append(out, data)
		}
	}
	return out
}

// EndOf is how the turn ended that ev ends, or "".
func EndOf(ev adapter.Event) types.Outcome {
	end, _ := ev.Data.(turnEnded)
	return types.Outcome(end.GetOutcome())
}

// Failures are why turns failed.
func Failures(events []adapter.Event) []types.TurnError {
	var out []types.TurnError
	for _, ev := range events {
		if end, _ := ev.Data.(turnEnded); end.GetError() != nil {
			out = append(out, why(end))
		}
	}
	return out
}

func why(end turnEnded) types.TurnError {
	e := end.GetError()
	out := types.TurnError{Type: types.ErrorType(e.GetType()), Message: e.GetMessage()}
	if e.HttpStatus != nil {
		status := int(e.GetHttpStatus())
		out.HTTPStatus = &status
	}
	return out
}

// running says how many turns and tasks events began, and which of them have no end.
func running(events []adapter.Event) (begun int, open map[string]bool) {
	open = map[string]bool{}
	for _, ev := range events {
		switch d := ev.Data.(type) {
		case turnStarted:
			begun, open["the turn of "+ev.ThreadID] = begun+1, true
		case turnEnded:
			delete(open, "the turn of "+ev.ThreadID)
		case taskStarted:
			begun, open["task "+d.TaskId] = begun+1, true
		case taskEnded:
			delete(open, "task "+d.TaskId)
		}
	}
	return begun, open
}

// Describe lists events for the message of a test that fails.
func Describe(events []adapter.Event) string {
	var b strings.Builder
	for i, ev := range events {
		fmt.Fprintf(&b, "\n  %d: %s on %s: %.300v", i, name(ev), ev.ThreadID, ev.Data)
		if ev.Err != nil {
			fmt.Fprintf(&b, " (%v)", ev.Err)
		}
	}
	return b.String()
}
