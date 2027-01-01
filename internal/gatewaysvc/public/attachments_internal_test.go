// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"testing"

	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func TestAttachmentMediaTypeDropsParameters(t *testing.T) {
	attachmentMediaType := func(in string) (string, error) {
		f := &publicv1.WrittenAttachment{Name: "a", MediaType: in}
		err := checkAttachment(f, "", "")
		return f.MediaType, err
	}
	for in, want := range map[string]string{
		"":                            "application/octet-stream",
		"image/PNG":                   "image/png",
		"text/plain;charset=utf-8":    "text/plain",
		" Text/Plain ; charset=UTF-8": "text/plain",
	} {
		if got, e := attachmentMediaType(in); e != nil || got != want {
			t.Errorf("attachmentMediaType(%q) = %q, %v; want %q", in, got, e, want)
		}
	}
	for _, in := range []string{"text", "text/", "/plain", "text/pl ain", ";charset=utf-8",
		`text/plain; charset="unterminated`, "text/plain;;;=", "image/png; @@@"} {
		if _, e := attachmentMediaType(in); e == nil {
			t.Errorf("attachmentMediaType(%q) is accepted", in)
		}
	}
}
