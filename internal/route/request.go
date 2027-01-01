// SPDX-License-Identifier: AGPL-3.0-only

package route

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	optionspb "go.paddockai.dev/agentsdk/proto/paddock"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

const (
	maxJSON   int64 = 1 << 20
	maxUpload       = 101 << 20
)

// Body is the raw body of the request. Reading more than most bytes of it fails, and one that says beforehand
// that it has more fails before it is read.
func (c *Call) Body(most int64) io.Reader {
	if c.r.ContentLength > most {
		return body{refused: &http.MaxBytesError{Limit: most}}
	}
	return body{Reader: http.MaxBytesReader(c.w, c.r.Body, most)}
}

type body struct {
	io.Reader
	refused error
}

func (b body) Read(p []byte) (n int, err error) {
	if err = b.refused; err == nil {
		n, err = b.Reader.Read(p)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		err = unreadable(err)
	}
	return n, err
}

// Param is a part of the path, which the messages of a stream with two directions do not hold.
func (c *Call) Param(name string) string { return c.r.PathValue(name) }

// Query is a parameter of the query, for Access, which runs before the request is decoded.
func (c *Call) Query(name string) []string { return c.r.URL.Query()[name] }

// decode fills a request message from the path, the query and the body.
func (c *Call) decode(in any) error {
	msg := in.(proto.Message).ProtoReflect()
	fields := msg.Descriptor().Fields()
	whole := c.method.body == "*"
	if whole {
		if err := c.decodeWhole(msg); err != nil {
			return err
		}
	}
	query := c.r.URL.Query()
	for name := range query {
		if fields.ByJSONName(name) == nil {
			return apierror.Invalid(name, "the route has no parameter %s", name)
		}
	}
	if last := c.r.Header.Get("Last-Event-ID"); last != "" && c.method.desc.IsStreamingServer() {
		query.Set("since", last)
		query.Set("after", last)
	}
	for i := range fields.Len() {
		fd := fields.Get(i)
		values := query[fd.JSONName()]
		if !fd.IsList() && query.Get(fd.JSONName()) == "" {
			values = nil
		}
		switch inPath := c.r.PathValue(string(fd.Name())); {
		case inPath != "":
			values = []string{inPath}
		case string(fd.Name()) == c.method.body:
			if raw, ok := msg.Mutable(fd).Message().Interface().(*httpbody.HttpBody); ok {
				raw.ContentType = c.r.Header.Get("Content-Type")
			} else if err := c.decodeJSON(msg.Mutable(fd).Message()); err != nil {
				return err
			}
			continue
		case whole:
			continue
		}
		if unset := option[int64](fd, optionspb.E_Unset); len(values) == 0 && unset > 0 {
			values = []string{strconv.FormatInt(unset, 10)}
		}
		for _, v := range values {
			if err := setText(msg, fd, v); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Call) decodeJSON(msg protoreflect.Message) error {
	b, err := io.ReadAll(c.Body(cmp.Or(c.method.options.GetMaxBody(), maxJSON)))
	switch {
	case err != nil:
		return err
	case len(b) == 0 && c.method.options.GetOptionalBody():
		return nil
	case len(b) == 0:
		return apierror.Invalid("body", "the request needs a JSON body")
	}
	var body struct{ Message json.RawMessage }
	fd := msg.Descriptor().Fields().ByName("message")
	if fd != nil && fd.Message() != nil && json.Unmarshal(b, &body) == nil {
		c.message = c.message || len(body.Message) > 0 && string(body.Message) != "null"
	}
	if err := corejson.Unmarshal(b, msg.Interface()); err != nil {
		return apierror.BadJSON(err)
	}
	return known("", msg)
}

// known refuses a value that the contract does not list, in the message and in the ones that it holds.
func known(at string, msg protoreflect.Message) (err error) {
	msg.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() || fd.IsMap():
		case fd.Message() != nil:
			err = known(at+fd.JSONName()+".", v.Message())
		case fd.Kind() == protoreflect.StringKind:
			err = allowed(at, fd, v.String())
		}
		return err == nil
	})
	return err
}

// errUnread tells of a body that broke off or is too long: which request it was is not known, so nothing is kept of it.
var errUnread = errors.New("the body was not read to its end")

func unreadable(err error) error {
	var large *http.MaxBytesError
	if !errors.As(err, &large) {
		err = apierror.Invalid("body", "the body cannot be read: %v", err)
	}
	return fmt.Errorf("%w: %w", errUnread, err)
}

// decodeWhole reads a body that is the message itself: JSON, or a form with a part for each field when one is bytes.
func (c *Call) decodeWhole(msg protoreflect.Message) error {
	fields := msg.Descriptor().Fields()
	var file protoreflect.FieldDescriptor
	for i := range fields.Len() {
		if fields.Get(i).Kind() == protoreflect.BytesKind {
			file = fields.Get(i)
		}
	}
	if file == nil {
		return c.decodeJSON(msg)
	}
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, maxUpload)
	form, err := c.r.MultipartReader()
	if err != nil {
		return apierror.Invalid("body", "send multipart/form-data")
	}
	for {
		part, err := form.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return unreadable(err)
		}
		name := part.FormName()
		fd := fields.ByJSONName(name)
		switch {
		case fd == nil || c.r.PathValue(string(fd.Name())) != "":
			return apierror.Invalid(name, "unknown part %s", name)
		case msg.Has(fd):
			return apierror.Invalid(name, "the part %s appears more than once", name)
		}
		b, err := io.ReadAll(part)
		if err != nil {
			return unreadable(err)
		}
		if fd == file {
			msg.Set(fd, protoreflect.ValueOfBytes(b))
		} else if err := setText(msg, fd, string(b)); err != nil {
			return err
		}
	}
	if !msg.Has(file) {
		return apierror.Invalid(file.JSONName(), "the part %s is required", file.JSONName())
	}
	return nil
}

func option[T any](fd protoreflect.FieldDescriptor, x protoreflect.ExtensionType) (v T) {
	v, _ = proto.GetExtension(fd.Options(), x).(T)
	return v
}

func allowed(at string, fd protoreflect.FieldDescriptor, text string) error {
	values := option[string](fd, optionspb.E_Values)
	if values == "" || slices.Contains(strings.Split(values, "|"), text) {
		return nil
	}
	return apierror.Invalid(at+fd.JSONName(), "want %s, got %q", strings.ReplaceAll(values, "|", ", "), text)
}

// setText sets a field from the text of a path segment or a query parameter, within what the contract allows for it.
func setText(msg protoreflect.Message, fd protoreflect.FieldDescriptor, text string) error {
	name := fd.JSONName()
	var v protoreflect.Value
	switch fd.Kind() {
	case protoreflect.StringKind:
		if err := allowed("", fd, text); err != nil {
			return err
		}
		v = protoreflect.ValueOfString(text)
	case protoreflect.BoolKind:
		b, err := strconv.ParseBool(text)
		if err != nil {
			return apierror.Invalid(name, "want true or false, got %q", text)
		}
		v = protoreflect.ValueOfBool(b)
	case protoreflect.Int32Kind, protoreflect.Int64Kind:
		n, err := strconv.ParseInt(text, 10, 64)
		most := option[int64](fd, optionspb.E_Most)
		switch {
		case most > 0 && (err != nil || n < 1 || n > most):
			return apierror.Invalid(name, "want 1 to %d", most)
		case err != nil || n < 0:
			return apierror.Invalid(name, "want a number of 0 or more")
		}
		if v = protoreflect.ValueOfInt64(n); fd.Kind() == protoreflect.Int32Kind {
			v = protoreflect.ValueOfInt32(int32(n))
		}
	case protoreflect.MessageKind:
		scalar := msg.NewField(fd).Message()
		scalar.Set(scalar.Descriptor().Fields().Get(0), protoreflect.ValueOfString(text))
		v = protoreflect.ValueOfMessage(scalar)
	}
	if fd.IsList() {
		msg.Mutable(fd).List().Append(v)
		return nil
	}
	msg.Set(fd, v)
	return nil
}
