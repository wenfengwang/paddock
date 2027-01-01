// SPDX-License-Identifier: AGPL-3.0-only

package route

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/klauspost/compress/gzhttp"
	"github.com/klauspost/compress/gzip"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/byterange"
	"github.com/wenfengwang/paddock/internal/platform/server"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// Heartbeat is how often a stream that is otherwise silent sends a comment.
var Heartbeat = 15 * time.Second

// ErrExpired is why the context of a stream ends when the client token does.
var ErrExpired = errors.New("the token has expired")

// stream runs a method that sends more than one message. One that has done its checks but has nothing to send
// yet opens the stream with SendHeader; until then an error is a response of its own.
func (s *Server) stream(ctx context.Context, c *Call, run func(grpc.ServerStream) error) error {
	open := context.WithCancel
	if c.method.verb == http.MethodGet {
		open = server.UntilStop
	}
	ctx, cancel := open(ctx)
	defer cancel()
	if c.method.desc.IsStreamingClient() {
		return s.socket(ctx, c, run)
	}
	if c.Token != nil && c.method.verb == http.MethodGet {
		ctx, cancel = context.WithTimeoutCause(ctx, time.Unix(c.Token.ExpiresAt, 0).Sub(s.Now()), ErrExpired)
	}
	e := &events{ctx: ctx, c: c}
	var beats sync.WaitGroup
	beats.Go(func() {
		t := time.NewTicker(Heartbeat)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				e.beat()
			}
		}
	})
	err := run(e)
	if ctx.Err() != nil && c.started {
		err = nil
	}
	cancel()
	beats.Wait()
	if zipped, ok := e.out.(*gzip.Writer); ok {
		_ = zipped.Close()
	}
	return err
}

// events is a stream of server-sent events, each named by the case that is set in its message.
type events struct {
	ctx context.Context
	c   *Call
	mu  sync.Mutex
	to  http.ResponseWriter
	out interface {
		io.Writer
		Flush() error
	}
}

func (e *events) Context() context.Context     { return e.ctx }
func (e *events) SetHeader(metadata.MD) error  { return nil }
func (e *events) SetTrailer(metadata.MD)       {}
func (e *events) RecvMsg(m any) error          { return e.c.decode(m) }
func (e *events) SendHeader(metadata.MD) error { return e.write(nil) }

func (e *events) SendMsg(m any) error {
	name, id, held := unwrap(m.(proto.Message).ProtoReflect())
	data, err := corejson.Marshal(held)
	if err != nil {
		return err
	}
	if id != "" {
		id = "id: " + id + "\n"
	}
	return e.write(fmt.Appendf(nil, "event: %s\n%sdata: %s\n\n", name, id, data))
}

// unwrap gives the case that is set in a frame, the place in the stream after it if it has one, and what the
// case holds, which is told its own name when it has a field for that.
func unwrap(frame protoreflect.Message) (name, id string, held proto.Message) {
	fd := frame.WhichOneof(frame.Descriptor().Oneofs().Get(0))
	m, fields := frame.Get(fd).Message(), fd.Message().Fields()
	if kind := fields.ByName("kind"); kind != nil {
		m.Set(kind, protoreflect.ValueOfString(fd.JSONName()))
	}
	if seq := fields.ByName("seq"); seq != nil && fd.Name() == "event" {
		id = m.Get(seq).String()
	}
	if cursor := fields.ByName("cursor"); cursor != nil && m.Has(cursor) {
		id = m.Get(cursor).Message().Interface().(*publicv1.Cursor).GetValue()
	}
	return fd.JSONName(), id, m.Interface()
}

func (e *events) beat() {
	if e.mu.Lock(); !e.c.started {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()
	_ = e.write([]byte(": keepalive\n\n"))
}

func (e *events) write(b []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.c.started {
		e.open()
	}
	if _, err := e.out.Write(b); err != nil {
		return err
	}
	if err := e.out.Flush(); err != nil {
		return err
	}
	return http.NewResponseController(e.to).Flush()
}

// open goes past the writer that compresses other answers: it would keep the headers until there is enough to compress.
func (e *events) open() {
	e.to = e.c.w.(interface{ Unwrap() http.ResponseWriter }).Unwrap()
	h := e.to.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	e.out = bufio.NewWriter(e.to)
	switch e.c.w.(type) {
	case *gzhttp.GzipResponseWriter, gzhttp.GzipResponseWriterWithCloseNotify:
		h.Set("Content-Encoding", "gzip")
		e.out, _ = gzip.NewWriterLevel(e.to, gzip.StatelessCompression)
	}
	e.to.WriteHeader(http.StatusOK)
	e.c.started = true
}

// Content answers with a file of size bytes, or with the range of it that the request asks for. send writes
// the bytes from offset on. An error before the first of them is an answer of its own, a later one breaks the
// connection off.
func (c *Call) Content(mediaType string, size int64,
	send func(w io.Writer, offset, length int64) error) (*httpbody.HttpBody, error) {
	h := c.w.Header()
	part, ranged, ok := byterange.Parse(c.r.Header.Get("Range"), size)
	if !ok {
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		return nil, apierror.New(http.StatusRequestedRangeNotSatisfiable, "range_not_satisfiable", "",
			"the range is outside the file of %d bytes", size)
	}
	if !ranged {
		part.Length = size
	}
	out := &file{Writer: c.w, open: sync.OnceFunc(func() {
		status := http.StatusOK
		if ranged {
			status = http.StatusPartialContent
			h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", part.Offset, part.Offset+part.Length-1, size))
		}
		h.Set("Content-Type", mediaType)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Accept-Ranges", "bytes")
		h.Set("Content-Length", strconv.FormatInt(part.Length, 10))
		c.w.WriteHeader(status)
		c.started = true
	})}
	err := send(out, part.Offset, part.Length)
	if err == nil {
		out.open()
	}
	return nil, err
}

// file is the answer to a read of a file, which begins with its first byte.
type file struct {
	io.Writer
	open func()
}

func (f *file) Write(b []byte) (int, error) {
	f.open()
	return f.Writer.Write(b)
}

// Chunks reads the pieces that next gives, until its error.
func Chunks(next func() ([]byte, error)) io.Reader { return &chunks{next: next} }

type chunks struct {
	next func() ([]byte, error)
	data []byte
}

func (c *chunks) Read(p []byte) (n int, err error) {
	for len(c.data) == 0 {
		if c.data, err = c.next(); err != nil {
			return 0, err
		}
	}
	n = copy(p, c.data)
	c.data = c.data[n:]
	return n, nil
}
