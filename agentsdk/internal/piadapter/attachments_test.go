// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"go.paddockai.dev/agentsdk/types"
)

// TestAttachmentsAreImages: prompt and steer carry their native
// attachments in images, base64 with the media type.
func TestAttachmentsAreImages(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.steer("s1", "also this")
	tr.steerTaken("also this")
	tr.reply(2000, "noted")
	tr.settled(false)
	a, state := env.open(t, invocation(t, tr))
	png, gif := []byte("png"), []byte("gif")
	first := userMsg("m1", "look\n\nAttachment: /w/a.png")
	first.Files = []types.Attachment{{Path: "/w/a.png", MediaType: "image/png", Data: png}}
	if err := a.StartTurn(first); err != nil {
		t.Fatal(err)
	}
	steer := userMsg("m2", "also this")
	steer.Files = []types.Attachment{{Path: "/w/b.gif", MediaType: "image/gif", Data: gif}}
	if err := a.Deliver(steer); err != nil {
		t.Fatal(err)
	}
	untilTurnEnded(t, a)
	images := map[string][]any{}
	for _, raw := range state.Received(t, 1) {
		var m map[string]any
		json.Unmarshal(raw, &m)
		if typ, _ := m["type"].(string); typ == "prompt" || typ == "steer" {
			images[typ], _ = m["images"].([]any)
		}
	}
	img := func(data []byte, mt string) []any {
		return []any{map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString(data), "mimeType": mt}}
	}
	if !reflect.DeepEqual(images["prompt"], img(png, "image/png")) || !reflect.DeepEqual(images["steer"], img(gif, "image/gif")) {
		t.Fatalf("images %v", images)
	}
	if slices.ContainsFunc(Capabilities().Attachments, func(a types.NativeAttachment) bool { return !a.Inline }) {
		t.Error("Pi gets the data of an image, so who gives it has to read the file")
	}
}
