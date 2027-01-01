// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	"github.com/wenfengwang/paddock/internal/platform/sandboxfile"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

const (
	maxAttachments     = 10
	maxAttachment      = 20 << 20
	maxAttachmentTotal = 32 << 20
	attachmentRoot     = "/home/user/workspace/.paddock/attachments/"
	maxHeldRange       = 1 << 20
)

var (
	errAttachmentChanged = errors.New("public: the attachment's file changed after the send")
	digest               = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// checkAttachment also gives the media type its one form.
func checkAttachment(f *publicv1.WrittenAttachment, nameField, typeField string) error {
	if n := f.Name; n == "" || n == "." || n == ".." || len(n) > 255 || !utf8.ValidString(n) ||
		strings.ContainsAny(n, "/\x00") {
		return apierror.Invalid(nameField,
			"a name is 1 to 255 bytes of UTF-8 without / and NUL, and not . or .., got %q", n)
	}
	mediaType, _, err := mime.ParseMediaType(cmp.Or(f.MediaType, "application/octet-stream"))
	if err != nil || !strings.Contains(mediaType, "/") {
		return apierror.Invalid(typeField, "a media type is type/subtype with valid parameters, got %q", f.MediaType)
	}
	f.MediaType = mediaType
	return nil
}

// attachment is a file as the log has it. Where it lies follows from the message's id and the file's name.
func attachment(messageID string, f *publicv1.WrittenAttachment) *corev1.Attachment {
	return &corev1.Attachment{Name: f.Name, Path: attachmentRoot + messageID + "/" + f.Name, MediaType: f.MediaType,
		Size: f.Size, Sha256: f.Sha256}
}

// attachments are the files that a message names as their writes have answered.
func attachments(m *publicv1.SessionMessage) (out []*corev1.Attachment, err error) {
	files, total := m.GetAttachments(), int64(0)
	switch {
	case len(files) > 0 && m.MessageId == nil:
		return nil, apierror.Invalid("messageId", "attachments go with the message id that they were written for")
	case len(files) > maxAttachments:
		return nil, apierror.Invalid("attachments", "a message has at most %d attachments", maxAttachments)
	}
	for _, f := range files {
		if err := checkAttachment(f, "attachments", "attachments"); err != nil {
			return nil, err
		}
		switch total += f.Size; {
		case slices.ContainsFunc(out, func(a *corev1.Attachment) bool { return a.Name == f.Name }):
			return nil, apierror.Invalid("attachments", "two attachments are named %q", f.Name)
		case f.Size < 0 || !digest.MatchString(f.Sha256):
			return nil, apierror.Invalid("attachments",
				"attachment %q needs the size and the sha256 that its write answered", f.Name)
		case f.Size > maxAttachment || total > maxAttachmentTotal:
			return nil, apierror.TooLarge("an attachment has at most 20 MiB, and those of a message 32 MiB together")
		}
		out = append(out, attachment(m.GetMessageId(), f))
	}
	return out, nil
}

func (s *Server) WriteAttachment(ctx context.Context,
	in *publicv1.WriteAttachmentRequest) (*publicv1.WrittenAttachment, error) {
	return s.writeAttachment(ctx, in.GetMessageId(), in.GetName(), in.GetBody())
}

func (s *Server) WriteFirstAttachment(ctx context.Context,
	in *publicv1.WriteFirstAttachmentRequest) (*publicv1.WrittenAttachment, error) {
	return s.writeAttachment(ctx, in.GetMessageId(), in.GetName(), in.GetBody())
}

// writeAttachment writes a file for a message that is not in the log yet. It asks the log again when all of the
// body is there: a slow upload must not replace the file of a message that was sent meanwhile.
func (s *Server) writeAttachment(ctx context.Context, messageID, name string,
	body *httpbody.HttpBody) (*publicv1.WrittenAttachment, error) {
	c, file := route.Of(ctx), &publicv1.WrittenAttachment{Name: name, MediaType: body.GetContentType()}
	if !ids.Valid("msg", messageID) {
		return nil, apierror.Invalid("messageId", "a message id is msg_ and a ULID")
	}
	if err := checkAttachment(file, "name", "Content-Type"); err != nil {
		return nil, err
	}
	sent, err := s.messageByID(ctx, c.Agent, messageID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sum := sha256.New()
	content := io.TeeReader(c.Body(maxAttachment), sum)
	if sent != nil {
		file.Size, err = io.Copy(io.Discard, content)
	} else {
		var out *sandboxfile.File
		to := &svcv1.WriteFileHeader{AgentId: c.Agent, Path: attachment(messageID, file).Path, Whole: true}
		out, err = sandboxfile.Send(ctx, s.Runtime, to, content,
			func(err error) error { return s.sandboxError(ctx, c.Agent, err) })
		if err == nil {
			file.Size = out.Size
			sent, err = s.messageByID(ctx, c.Agent, messageID)
		}
		if err == nil && sent == nil {
			err = out.Close()
		}
	}
	if errors.As(err, new(*http.MaxBytesError)) {
		err = apierror.TooLarge("attachment %q is over 20 MiB", name)
	}
	if err != nil {
		return nil, err
	}
	file.Sha256 = hex.EncodeToString(sum.Sum(nil))
	same := func(a *corev1.Attachment) bool { return proto.Equal(a, attachment(messageID, file)) }
	if sent != nil && (c.Session != "" && c.Session != sent.GetSessionId() ||
		!slices.ContainsFunc(attached(sent), same)) {
		return nil, control.ErrMessageIDExists
	}
	return file, nil
}

// messageByID is the event of the agent's log that brought a message, or nil.
func (s *Server) messageByID(ctx context.Context, agentID, messageID string) (*corev1.Event, error) {
	m, err := projection.MessageByID(ctx, s.Pool, agentID, messageID)
	if err != nil || m == nil {
		return nil, err
	}
	return eventstore.At(ctx, s.Pool, agentID, m.Seq)
}

func attached(e *corev1.Event) []*corev1.Attachment {
	return e.GetData().GetMessageQueued().GetMessage().GetText().GetAttachments()
}

func (s *Server) sandboxError(ctx context.Context, agentID string, err error) error {
	if e := sandboxerr.Map(ctx, s.Runtime, agentID, err); e != nil {
		return e
	}
	if code := status.Code(err); code == codes.FailedPrecondition || code == codes.NotFound {
		return apierror.Conflict("file_type", "%s", status.Convert(err).Message())
	}
	return fmt.Errorf("public: write an attachment: %w", err)
}

func attachmentChanged() *apierror.Error {
	return apierror.Conflict("attachment_changed", "the attachment's file changed after the send")
}

// readError says why the file of an attachment cannot be read.
func (s *Server) readError(ctx context.Context, agentID string, err error) error {
	switch code := status.Code(err); {
	case err == nil:
		return nil
	case errors.Is(err, errAttachmentChanged):
		return attachmentChanged()
	case code == codes.NotFound:
		return apierror.NotFound("the attachment's file is gone")
	case code == codes.FailedPrecondition:
		err = attachmentChanged()
	}
	if e := sandboxerr.Map(ctx, s.Runtime, agentID, err); e != nil {
		return e
	}
	return err
}

func (s *Server) ReadAttachment(ctx context.Context, in *publicv1.ReadAttachmentRequest) (*httpbody.HttpBody, error) {
	c := route.Of(ctx)
	fact, err := s.attachmentFact(ctx, c, in.GetMessageId(), in.GetName())
	if err != nil {
		return nil, err
	}
	// No byte is sent of a file that changed: a short range is held until the file is checked, a long one is
	// read twice.
	return c.Content(fact.GetMediaType(), fact.GetSize(), func(w io.Writer, offset, length int64) error {
		var held bytes.Buffer
		first := io.Writer(&held)
		if length > maxHeldRange {
			first = io.Discard
		}
		err := s.copyAttachment(ctx, c.Agent, fact, first, offset, length)
		if err == nil && length > maxHeldRange {
			err = s.copyAttachment(ctx, c.Agent, fact, w, offset, length)
		} else if err == nil {
			_, err = held.WriteTo(w)
		}
		return s.readError(ctx, c.Agent, err)
	})
}

func (s *Server) attachmentFact(ctx context.Context, c *route.Call,
	messageID, name string) (*corev1.Attachment, error) {
	var sent *corev1.Event
	var err error
	if ids.Valid("msg", messageID) {
		sent, err = s.messageByID(ctx, c.Agent, messageID)
	}
	if err != nil {
		return nil, err
	}
	if sent.GetSessionId() != c.Session {
		return nil, apierror.NotFound("no such message in the session")
	}
	for _, at := range attached(sent) {
		if at.GetName() == name {
			return at, nil
		}
	}
	return nil, apierror.NotFound("the message has no attachment %q", path.Base(name))
}

// copyAttachment writes a range of an attachment's file and reads all of it, to see that it is still what was sent.
func (s *Server) copyAttachment(ctx context.Context, agentID string, fact *corev1.Attachment, w io.Writer,
	offset, length int64) error {
	stream, err := s.Runtime.ReadFile(ctx, &svcv1.ReadFileRequest{AgentId: agentID, Path: fact.GetPath()})
	if err != nil {
		return err
	}
	sum := sha256.New()
	file := io.TeeReader(io.LimitReader(route.Chunks(func() ([]byte, error) {
		c, err := stream.Recv()
		return c.GetData(), err
	}), fact.GetSize()+1), sum)
	if _, err = io.CopyN(io.Discard, file, offset); err == nil {
		_, err = io.CopyN(w, file, length)
	}
	if err == nil {
		_, err = io.Copy(io.Discard, file)
	}
	if errors.Is(err, io.EOF) || err == nil && hex.EncodeToString(sum.Sum(nil)) != fact.GetSha256() {
		err = errAttachmentChanged
	}
	return err
}
