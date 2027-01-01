// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"slices"
	"testing"
)

const attachedMessage = `{"message":{"id":"msg_a","kind":"user.text","text":"look","attachments":[` +
	`{"name":"a.png","path":"/home/user/workspace/.paddock/attachments/msg_a/a.png","mediaType":"image/png","size":3,"sha256":"aa"},` +
	`{"name":"b.zip","path":"/home/user/workspace/.paddock/attachments/msg_a/b.zip","mediaType":"application/zip","size":4,"sha256":"bb"}],"replyTo":null,"metadata":{}}}`

func TestInputAttachmentsAndDelivery(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_1", "msg_u1")
	b.ev("message.queued", "main", "", attachedMessage)
	f := b.fold()
	q := f.Queue()
	if len(q) != 1 || len(q[0].Message.GetText().GetAttachments()) != 2 {
		t.Fatalf("queue %v", q)
	}
	if a := q[0].Message.GetText().Attachments[0]; a.Name != "a.png" || a.MediaType != "image/png" || a.Size != 3 || a.Sha256 != "aa" || q[0].Deliveries != nil ||
		a.Path != "/home/user/workspace/.paddock/attachments/msg_a/a.png" {
		t.Fatalf("a queued attachment %v", a)
	}
	b.ev("message.accepted", "main", "trn_1", `{"messageId":"msg_a","deliveries":["native","path"]}`)
	f = b.fold()
	it, ok := findItem(f, "msg_a")
	if !ok {
		t.Fatal("the steered input is not in the view")
	}
	if it.State != "accepted" || it.GetQueuedDuringTurn() != it.GetTurnId() || !slices.Equal(it.Deliveries, []string{"native", "path"}) {
		t.Fatalf("an accepted input %v", it)
	}
	if it.Message.GetText().GetText() != "look" {
		t.Fatal("the view's text is not the text sent")
	}
	other, _ := findItem(f, "msg_u1")
	if other.Message.GetText().Attachments != nil || other.Deliveries != nil {
		t.Fatal("an input without attachments has some")
	}
}
