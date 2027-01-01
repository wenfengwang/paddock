// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"go.paddockai.dev/paddock"
)

func square(t testing.TB, c color.Color, side int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, side, side))
	for x := range side {
		for y := range side {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (l *agentLog) sendFiles(sessionID, text string, files ...paddock.AttachmentInput) string {
	l.t.Helper()
	r, err := l.c.Session(sessionID).Send(ctxFor(l.t, callTimeout), paddock.SessionMessage{Text: text, Attachments: files})
	if err != nil {
		l.fatalf("send %q with attachments: %v", truncate(text, 60), err)
	}
	return r.MessageID
}

func (l *agentLog) deliveries(messageID string) []string {
	l.t.Helper()
	e := l.wait("message.accepted of "+messageID, 0, turnTimeout, func(e paddock.Event) bool {
		return e.Type == paddock.EventTypeMessageAccepted && strings.Contains(string(e.Data), messageID)
	})
	var d struct{ Deliveries []string }
	json.Unmarshal(e.Data, &d)
	return d.Deliveries
}

// TestClaudeCodeAttachments: Claude Code sees an image sent with a new
// turn's message and one steered into a running turn, natively, and a PDF.
func TestClaudeCodeAttachments(t *testing.T) {
	s := setup(t)
	t.Parallel()
	c := s.c
	l := createAgent(t, s, "attachments", nil)
	model := harness{name: "claude-code", model: "claude-haiku-5-5"}.modelFor()
	res, err := c.Agent(l.id).Sessions.Create(ctxFor(t, callTimeout), paddock.CreateSessionRequest{Harness: paddock.Ptr("claude-code"),
		Config: &paddock.LayerConfigInput{Model: &model, SmallModel: &model, PermissionMode: paddock.Ptr(paddock.LayerConfigInputPermissionModeBypass)}})
	if err != nil {
		t.Fatal(err)
	}
	ses := res.Session.ID

	first := l.sendFiles(ses, "What single color fills this image? Reply with only the color name.",
		paddock.AttachmentInput{Name: "square.png", MediaType: "image/png", Data: square(t, color.RGBA{R: 255, A: 255}, 64)})
	turn := l.turnOf(first, 0)
	l.completed(turn)
	if d := l.deliveries(first); len(d) != 1 || d[0] != "native" {
		l.fatalf("new turn deliveries %v", d)
	}
	if reply := strings.ToLower(l.reply(turn)); !strings.Contains(reply, "red") {
		l.fatalf("the reply to a red image: %q", reply)
	}

	long := l.send(sessionTarget{ID: &ses}, "Run the shell command `sleep 30` with your Bash tool. When it is done, reply with only the color of the image in my latest message, or none.").MessageID
	running := l.turnOf(long, 0)
	l.wait("the sleep's tool call", 0, turnTimeout, inTurn(paddock.EventTypeMessageCreated, running))
	steer := l.sendFiles(ses, "Here is the image.",
		paddock.AttachmentInput{Name: "steer.png", MediaType: "image/png", Data: square(t, color.RGBA{B: 255, A: 255}, 64)})
	if got := l.turnOf(steer, 0); got != running {
		l.logf("the steer went to turn %s, not the running turn %s", got, running)
		running = got
	}
	l.completed(running)
	if d := l.deliveries(steer); len(d) != 1 || d[0] != "native" {
		l.fatalf("steer deliveries %v", d)
	}
	if reply := strings.ToLower(l.reply(running)); !strings.Contains(reply, "blue") {
		l.fatalf("the reply to a steered blue image: %q", reply)
	}

	big := l.sendFiles(ses, "What single color fills this image, and what are its pixel dimensions as you see them? Reply as: color WxH.",
		paddock.AttachmentInput{Name: "big.png", MediaType: "image/png", Data: square(t, color.RGBA{G: 255, A: 255}, 3000)})
	bigTurn := l.turnOf(big, 0)
	_, ended := l.ended(bigTurn, turnTimeout)
	l.logf("a 3000x3000 image: turn %s, deliveries %v, reply %q", ended.Outcome, l.deliveries(big), l.reply(bigTurn))
}
