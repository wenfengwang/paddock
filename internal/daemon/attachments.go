// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const (
	deliveryNative      = "native"
	deliveryPath        = "path"
	deliveryUnavailable = "unavailable"
)

// harnessMessage is a message as the harness gets it, under the id that it has there.
func (d *Daemon) harnessMessage(caps types.Capabilities, id string, m *corev1.Message) (adapter.Message, []string) {
	out := adapter.Message{Message: proto.CloneOf(m)}
	out.Id = id
	atts := m.GetText().GetAttachments()
	if m.GetKind() != string(types.KindUserText) || len(atts) == 0 {
		return out, nil
	}
	deliveries := make([]string, len(atts))
	for i, at := range atts {
		path := d.attachmentPath(at.GetPath())
		n, ok := nativeFor(caps, at.GetMediaType(), at.GetSize())
		var data []byte
		var err error
		if ok && n.Inline {
			data, err = readAttachment(path, at)
		} else {
			err = checkAttachment(path, at)
		}
		if err != nil {
			deliveries[i] = deliveryUnavailable
			continue
		}
		if !ok {
			deliveries[i] = deliveryPath
			continue
		}
		deliveries[i] = deliveryNative
		out.Files = append(out.Files, types.Attachment{Path: path, MediaType: at.GetMediaType(), Data: data})
	}
	out.Content = &corev1.Message_Text{Text: &corev1.TextContent{Text: d.textOf(m)}}
	return out, deliveries
}

func (d *Daemon) textOf(m *corev1.Message) string {
	var paths []string
	for _, at := range m.GetText().GetAttachments() {
		paths = append(paths, "Attachment: "+d.attachmentPath(at.GetPath()))
	}
	text := cmp.Or(m.GetSystem().GetText(), m.GetText().GetText())
	if text != "" && len(paths) > 0 {
		text += "\n\n"
	}
	return text + strings.Join(paths, "\n")
}

var errAttachmentChanged = errors.New("daemon: the attachment's file is not the file sent")

func readAttachment(path string, at *corev1.Attachment) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, at.GetSize()+1))
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(data); int64(len(data)) != at.GetSize() || hex.EncodeToString(sum[:]) != at.GetSha256() {
		return nil, errAttachmentChanged
	}
	return data, nil
}

func checkAttachment(path string, at *corev1.Attachment) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, at.GetSize()+1))
	if err != nil {
		return err
	}
	if n != at.GetSize() || hex.EncodeToString(h.Sum(nil)) != at.GetSha256() {
		return errAttachmentChanged
	}
	return nil
}

func (d *Daemon) attachmentPath(p string) string {
	if rest, ok := strings.CutPrefix(p, sandboxlayout.Workspace+"/"); ok && d.cfg.Workspace != "" {
		return filepath.Join(d.cfg.Workspace, rest)
	}
	return p
}

func nativeFor(caps types.Capabilities, mediaType string, size int64) (types.NativeAttachment, bool) {
	i := slices.IndexFunc(caps.Attachments, func(n types.NativeAttachment) bool { return n.MediaType == mediaType })
	if i < 0 || (caps.Attachments[i].MaxSize != 0 && size > caps.Attachments[i].MaxSize) {
		return types.NativeAttachment{}, false
	}
	return caps.Attachments[i], true
}
