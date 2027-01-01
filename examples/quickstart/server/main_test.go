// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"os"
	"testing"

	"go.paddockai.dev/paddock"
)

func TestShowEndsOnTurnAlreadyEndedInSnapshot(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	done := show(paddock.ViewUpdate{Kind: paddock.UpdateSnapshot, Snapshot: &paddock.SessionWatchFrameSnapshot{
		Session: paddock.SessionSnapshot{Turns: []paddock.Turn{{
			ID:       "trn_1",
			ThreadID: "main",
			State:    paddock.TurnStateCompleted,
			EndedAt:  &paddock.Stamp{},
			Items: []paddock.Item{{
				State:   paddock.ItemStateComplete,
				Message: &paddock.Message{Kind: paddock.MessageKindAssistantText, Text: "2 3 5 7 11 13 17 19 23 29"},
			}},
		}}},
	}})
	os.Stdout = stdout
	w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !done {
		t.Error("show did not end on a snapshot whose last turn has ended")
	}
	if want := "2 3 5 7 11 13 17 19 23 29\n[turn completed]\n"; string(out) != want {
		t.Errorf("printed %q, want %q", out, want)
	}
}
