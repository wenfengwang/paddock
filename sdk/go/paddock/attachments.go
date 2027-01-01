// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"cmp"
	"context"
	"net/http"
	"slices"
)

// AttachmentInput is one file sent with a message, given as its bytes. It
// is written to /home/user/workspace/.paddock/attachments/<message id>/<Name>
// before the message is recorded.
type AttachmentInput struct {
	// Name is the file's name: UTF-8, 1 to 255 bytes, no "/" and no NUL,
	// not "." or "..". The names of one message differ.
	Name string
	// MediaType is type/subtype, as the caller declares it; the server
	// drops its parameters and lowercases it. Empty: application/octet-stream.
	MediaType string
	// Data is the file's bytes.
	Data []byte

	written *WrittenAttachment
}

// MarshalJSON writes the attachment as a message names it: as the server
// answered when the file was written.
func (a AttachmentInput) MarshalJSON() ([]byte, error) { return marshal(a.written) }

// writeAttachments writes the files of a message below its session or, for
// the first message of a create, below the agent, each with a request of its
// own. It returns the message that names them.
func writeAttachments(ctx context.Context, h handle, m SessionMessage, w writeOptions) (SessionMessage, error) {
	if len(m.Attachments) > 10 {
		return m, inputError("attachments", "a message has at most 10 attachments")
	}
	if m.MessageID == nil {
		m.MessageID = Ptr(NewMessageID())
	}
	m.Attachments = slices.Clone(m.Attachments)
	for i, a := range m.Attachments {
		r := request{method: http.MethodPut, path: h.at("messages/{messageId}/attachments/{attachments}", *m.MessageID, a.Name), body: a.Data,
			contentType: cmp.Or(a.MediaType, "application/octet-stream"), long: true, retry: retryMessage, write: w}
		written, err := call[WrittenAttachment](ctx, h.t, r, nil)
		if err != nil {
			return m, err
		}
		m.Attachments[i].written = written
	}
	return m, nil
}

// ReadAttachment reads one attachment of one of the session's inputs, named
// by the input's message id and the attachment's name, or a byte range of
// it. Any credential that reads the session may. It wakes a sleeping
// sandbox. A file changed since the send is 409 conflict with reason
// attachment_changed; one that is gone is 404.
func (s *SessionHandle) ReadAttachment(ctx context.Context, messageID, name string, opts ReadOptions) (*FileContent, error) {
	return readContent(ctx, s.t, s.at("messages/{messageId}/attachments/{name}", messageID, name), opts)
}
