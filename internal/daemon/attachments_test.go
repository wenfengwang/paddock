// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/account"
)

func TestHarnessMessageDeliveries(t *testing.T) {
	ws := t.TempDir()
	dir := filepath.Join(ws, ".paddock", "attachments", "msg_a")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"a.png": []byte("png"), "big.png": make([]byte, 11), "c.zip": []byte("zip"), "gone.png": []byte("gone"), "changed.png": []byte("old")}
	var atts []*corev1.Attachment
	for _, name := range []string{"a.png", "big.png", "c.zip", "gone.png", "changed.png"} {
		data := files[name]
		atts = append(atts, &corev1.Attachment{Name: name, Path: "/home/user/workspace/.paddock/attachments/msg_a/" + name,
			MediaType: map[bool]string{true: "application/zip", false: "image/png"}[name == "c.zip"], Size: int64(len(data)), Sha256: digest(data)})
		if name != "gone.png" {
			os.WriteFile(filepath.Join(dir, name), data, 0o644)
		}
	}
	os.WriteFile(filepath.Join(dir, "changed.png"), []byte("new"), 0o644)
	d := &Daemon{cfg: Config{Workspace: ws, User: account.Current()}}
	caps := types.Capabilities{Attachments: []types.NativeAttachment{{MediaType: "image/png", MaxSize: 10, Inline: true}}}
	m := &corev1.Message{Id: "msg_a", Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: "look", Attachments: atts}}}
	out, deliveries := d.harnessMessage(caps, "msg_a-2", m)
	if want := []string{"native", "path", "path", "unavailable", "unavailable"}; !reflect.DeepEqual(deliveries, want) {
		t.Fatalf("deliveries %v, want %v", deliveries, want)
	}
	if len(out.Files) != 1 || out.Files[0].Path != filepath.Join(dir, "a.png") || string(out.Files[0].Data) != "png" || out.Files[0].MediaType != "image/png" {
		t.Fatalf("native attachments %+v", out.Files)
	}
	want := "look\n\n"
	for i, name := range []string{"a.png", "big.png", "c.zip", "gone.png", "changed.png"} {
		if i > 0 {
			want += "\n"
		}
		want += "Attachment: " + filepath.Join(dir, name)
	}
	if got := out.GetText().GetText(); got != want || out.GetId() != "msg_a-2" {
		t.Fatalf("%s has the text %q, want %q", out.GetId(), got, want)
	}
	if m.GetText().GetText() != "look" || m.GetId() != "msg_a" {
		t.Fatal("the recorded message changed")
	}

	byPath, ds := d.harnessMessage(types.Capabilities{Attachments: []types.NativeAttachment{{MediaType: "image/png"}}}, "msg_a", m)
	if ds[0] != "native" || ds[1] != "native" || len(byPath.Files) != 2 || byPath.Files[0].Data != nil {
		t.Fatalf("a harness that takes the path: %v %+v", ds, byPath.Files)
	}

	plain, ds := d.harnessMessage(caps, "msg_b", &corev1.Message{Id: "msg_b", Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: "hi"}}})
	if ds != nil || plain.Files != nil {
		t.Fatalf("a message without attachments: %v %v", ds, plain.Files)
	}
	if got := plain.GetText().GetText(); got != "hi" {
		t.Fatalf("plain text %q", got)
	}
}

func TestHarnessMessageGrownAttachment(t *testing.T) {
	ws := t.TempDir()
	dir := filepath.Join(ws, ".paddock", "attachments", "msg_g")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sent := []byte("abc")
	grown := append(append([]byte{}, sent...), make([]byte, 1<<20)...)
	var atts []*corev1.Attachment
	for _, name := range []string{"grown.png", "grown.zip"} {
		atts = append(atts, &corev1.Attachment{Name: name, Path: "/home/user/workspace/.paddock/attachments/msg_g/" + name,
			MediaType: map[bool]string{true: "application/zip", false: "image/png"}[name == "grown.zip"], Size: int64(len(sent)), Sha256: digest(sent)})
		if err := os.WriteFile(filepath.Join(dir, name), grown, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkAttachment(filepath.Join(dir, "grown.zip"), atts[1]); !errors.Is(err, errAttachmentChanged) {
		t.Fatalf("check of a grown file = %v", err)
	}
	d := &Daemon{cfg: Config{Workspace: ws, User: account.Current()}}
	caps := types.Capabilities{Attachments: []types.NativeAttachment{{MediaType: "image/png"}}}
	m := &corev1.Message{Id: "msg_g", Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: "look", Attachments: atts}}}
	out, deliveries := d.harnessMessage(caps, "msg_g", m)
	if want := []string{"unavailable", "unavailable"}; !reflect.DeepEqual(deliveries, want) || len(out.Files) != 0 {
		t.Fatalf("deliveries %v, native %d", deliveries, len(out.Files))
	}
}

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
