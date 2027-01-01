// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"encoding/base64"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	"go.paddockai.dev/agentsdk/types"
)

func withAttachments(m adapter.Message, atts ...types.Attachment) adapter.Message {
	m.Files = atts
	return m
}

func sentBlocks(t *testing.T, e *env, id string) []any {
	t.Helper()
	for _, l := range received(t, e, 1) {
		if l["type"] == "user" && l["uuid"] == id {
			blocks, ok := l["message"].(map[string]any)["content"].([]any)
			if !ok {
				t.Fatalf("user line %s has no content blocks: %v", id, l)
			}
			return blocks
		}
	}
	t.Fatalf("no user line %s", id)
	return nil
}

func wantBlock(t *testing.T, b any, kind, mediaType string, data []byte) {
	t.Helper()
	m := b.(map[string]any)
	src, _ := m["source"].(map[string]any)
	if m["type"] != kind || src["type"] != "base64" || src["media_type"] != mediaType || src["data"] != base64.StdEncoding.EncodeToString(data) {
		t.Fatalf("block %v, want a base64 %s block of %s", m, kind, mediaType)
	}
}

// TestAttachmentsAreContentBlocks: a new turn's message and a steered one
// both carry their native attachments as image and document blocks after
// the text; a message without any stays a plain string.
func TestAttachmentsAreContentBlocks(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.sendUser("m2")
	tr.lifecycle("m2", "queued")
	tr.lifecycle("m2", "started")
	tr.sendUser("m3")
	tr.lifecycle("m3", "started")
	tr.result("success", "m1", "m2", "m3")
	tr.lifecycle("m2", "completed")
	tr.lifecycle("m3", "completed")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	png, pdf := []byte("png bytes"), []byte("%PDF")
	first := withAttachments(text("m1", "look\n\nAttachment: /w/a.png\nAttachment: /w/b.pdf"),
		types.Attachment{Path: "/w/a.png", MediaType: "image/png", Data: png},
		types.Attachment{Path: "/w/b.pdf", MediaType: "application/pdf", Data: pdf})
	if err := a.StartTurn(first); err != nil {
		t.Fatal(err)
	}
	a.Wait("TurnStarted", on[turnStarted](""))
	steer := withAttachments(text("m2", "and this\n\nAttachment: /w/c.webp"), types.Attachment{Path: "/w/c.webp", MediaType: "image/webp", Data: png})
	if err := a.Deliver(steer); err != nil {
		t.Fatalf("Deliver = %v", err)
	}
	if err := a.Deliver(text("m3", "plain")); err != nil {
		t.Fatalf("Deliver = %v", err)
	}
	a.Wait("the turn's end", mainTurnEnded)

	blocks := sentBlocks(t, e, "m1")
	if len(blocks) != 3 || blocks[0].(map[string]any)["type"] != "text" || blocks[0].(map[string]any)["text"] != "look\n\nAttachment: /w/a.png\nAttachment: /w/b.pdf" {
		t.Fatalf("m1 blocks %v", blocks)
	}
	wantBlock(t, blocks[1], "image", "image/png", png)
	wantBlock(t, blocks[2], "document", "application/pdf", pdf)
	blocks = sentBlocks(t, e, "m2")
	if len(blocks) != 2 {
		t.Fatalf("m2 blocks %v", blocks)
	}
	wantBlock(t, blocks[1], "image", "image/webp", png)
	for _, l := range received(t, e, 1) {
		if l["uuid"] == "m3" && l["message"].(map[string]any)["content"] != "plain" {
			t.Fatalf("a message without attachments is not a string: %v", l)
		}
	}
}
