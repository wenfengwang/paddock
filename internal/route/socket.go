// SPDX-License-Identifier: AGPL-3.0-only

package route

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/coder/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

const (
	subprotocol    = "paddock.terminal.v1"
	bearerProtocol = "bearer."
)

// socket is a stream with two directions, a WebSocket: a case of a frame that is bytes is a binary message,
// another one is JSON text with the case's name as its key.
type socket struct {
	ctx context.Context
	c   *Call
	ws  *websocket.Conn
}

func protocols(r *http.Request) (out []string) {
	for _, h := range r.Header.Values("Sec-WebSocket-Protocol") {
		for p := range strings.SplitSeq(h, ",") {
			out = append(out, strings.TrimSpace(p))
		}
	}
	return out
}

// bearerOf takes the token that a browser offers as a subprotocol, for want of a header.
func bearerOf(r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		return
	}
	for _, p := range protocols(r) {
		if token, ok := strings.CutPrefix(p, bearerProtocol); ok {
			r.Header.Set("Authorization", "Bearer "+token)
		}
	}
}

func (s *Server) socket(ctx context.Context, c *Call, run func(grpc.ServerStream) error) error {
	if !slices.Contains(protocols(c.r), subprotocol) {
		return apierror.Invalid("Sec-WebSocket-Protocol",
			"a WebSocket that offers the subprotocol %s is required", subprotocol)
	}
	k := &socket{ctx: ctx, c: c}
	err := run(k)
	if k.ws == nil {
		return err
	}
	defer k.ws.CloseNow()
	var refused *apierror.Error
	switch {
	case err == nil:
		_ = k.ws.Close(websocket.StatusNormalClosure, "")
	case errors.As(err, &refused) && refused.Status == http.StatusBadRequest:
		_ = k.ws.Close(websocket.StatusUnsupportedData, refused.Message)
	default:
		_ = k.ws.Close(websocket.StatusTryAgainLater, "the terminal's stream broke")
	}
	return nil
}

func (k *socket) Context() context.Context    { return k.ctx }
func (k *socket) SetHeader(metadata.MD) error { return nil }
func (k *socket) SetTrailer(metadata.MD)      {}

func (k *socket) SendHeader(metadata.MD) (err error) {
	k.c.started = true
	k.ws, err = websocket.Accept(k.c.w, k.c.r,
		&websocket.AcceptOptions{Subprotocols: []string{subprotocol}, InsecureSkipVerify: true})
	if err == nil {
		k.ws.SetReadLimit(maxJSON)
	}
	return err
}

func (k *socket) SendMsg(m any) error {
	frame := m.(proto.Message).ProtoReflect()
	fd := frame.WhichOneof(frame.Descriptor().Oneofs().Get(0))
	if fd.Kind() == protoreflect.BytesKind {
		return k.ws.Write(k.ctx, websocket.MessageBinary, frame.Get(fd).Bytes())
	}
	held, err := corejson.Marshal(frame.Get(fd).Message().Interface())
	if err != nil {
		return err
	}
	b, err := json.Marshal(map[string]json.RawMessage{fd.JSONName(): held})
	if err != nil {
		return err
	}
	return k.ws.Write(k.ctx, websocket.MessageText, b)
}

// RecvMsg passes over text whose key it does not know.
func (k *socket) RecvMsg(m any) error {
	frame := m.(proto.Message).ProtoReflect()
	fields := frame.Descriptor().Fields()
	for {
		typ, b, err := k.ws.Read(k.ctx)
		if err != nil {
			return err
		}
		if typ == websocket.MessageBinary {
			for i := range fields.Len() {
				if fields.Get(i).Kind() == protoreflect.BytesKind {
					frame.Set(fields.Get(i), protoreflect.ValueOfBytes(b))
				}
			}
			return nil
		}
		var cases map[string]json.RawMessage
		if err := json.Unmarshal(b, &cases); err != nil {
			return apierror.Invalid("frame", "a text frame is a JSON object")
		}
		for name, held := range cases {
			if fd := fields.ByJSONName(name); fd != nil && fd.Kind() == protoreflect.MessageKind {
				if err := corejson.Unmarshal(held, frame.Mutable(fd).Message().Interface()); err != nil {
					return apierror.BadJSON(err)
				}
				return nil
			}
		}
	}
}
