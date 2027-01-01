// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"reflect"
	"testing"

	"go.paddockai.dev/agentsdk/types"
)

// TestAttachmentsAreLocalImages: a new turn's message and a steered one
// carry their native attachments as localImage inputs after the text.
func TestAttachmentsAreLocalImages(t *testing.T) {
	s := newScript().started().
		send("turn/steer").reply(`{'turnId':'t1'}`).
		steered("m2").
		turnCompleted(mainThread, "t1", "completed")
	state := s.use(t)
	a := open(t, testLaunch(t))
	first := text("m1", "look\n\nAttachment: /w/a.png")
	first.Files = []types.Attachment{{Path: "/w/a.png", MediaType: "image/png", Data: []byte("png")}}
	if err := a.StartTurn(first); err != nil {
		t.Fatal(err)
	}
	steer := text("m2", "and\n\nAttachment: /w/b.jpg")
	steer.Files = []types.Attachment{{Path: "/w/b.jpg", MediaType: "image/jpeg", Data: []byte("jpg")}}
	if err := a.Deliver(steer); err != nil {
		t.Fatal(err)
	}
	a.end()
	input := func(method string) []any { return requested(t, state, 1, method)["input"].([]any) }
	want := func(text, path string) []any {
		return []any{
			map[string]any{"type": "text", "text": text, "text_elements": []any{}},
			map[string]any{"type": "localImage", "path": path},
		}
	}
	if got := input("turn/start"); !reflect.DeepEqual(got, want("look\n\nAttachment: /w/a.png", "/w/a.png")) {
		t.Errorf("turn/start input %v", got)
	}
	if got := input("turn/steer"); !reflect.DeepEqual(got, want("and\n\nAttachment: /w/b.jpg", "/w/b.jpg")) {
		t.Errorf("turn/steer input %v", got)
	}
}
