// SPDX-License-Identifier: AGPL-3.0-only

// Package route serves the services of api/proto/paddock/public/v1 over HTTP.
// A route is a method of a service: its request message holds everything that
// the request carries, its options say who may call it, and what it returns is
// the answer.
package route

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/gzhttp"
	optionspb "go.paddockai.dev/agentsdk/proto/paddock"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/server"
)

type Options struct {
	DB *pgxpool.Pool
	// Receipts is the table that keeps the answers of writes.
	Receipts string
	Access   Access
	Now      func() time.Time
	Log      *slog.Logger
}

type Server struct {
	Options
	http.Handler
	mux      *http.ServeMux
	compress func(http.Handler) http.HandlerFunc
	methods  map[string][]*method
}

type method struct {
	desc             protoreflect.MethodDescriptor
	options          *optionspb.RouteOptions
	verb, path, body string

	run   func(ctx context.Context, c *Call) error
	serve http.HandlerFunc
}

func newMethod(desc protoreflect.MethodDescriptor) *method {
	rule := proto.GetExtension(desc.Options(), annotations.E_Http).(*annotations.HttpRule)
	r := rule.ProtoReflect()
	verb := r.WhichOneof(r.Descriptor().Oneofs().ByName("pattern"))
	return &method{desc: desc, options: proto.GetExtension(desc.Options(), optionspb.E_Route).(*optionspb.RouteOptions),
		verb: strings.ToUpper(string(verb.Name())), path: r.Get(verb).String(), body: rule.GetBody()}
}

// Call is a request on its way through its route.
type Call struct {
	Caller
	Target
	RequestID string
	// Tx is the transaction of a write.
	Tx *changes.Tx
	// Resumed tells a write that an earlier request with its key was cut Outside: what that one committed is there.
	Resumed bool

	server  *Server
	method  *method
	w       http.ResponseWriter
	r       *http.Request
	receipt receipt
	message bool  // a retry is known by the message's id, and no key is needed
	refused error // why the request is not one of the route
	started bool
}

type callKey struct{}

// Of returns the call that a method runs for.
func Of(ctx context.Context) *Call { return ctx.Value(callKey{}).(*Call) }

func (c *Call) Options() *optionspb.RouteOptions { return c.method.options }

// Name is the full name of the route's method in the contract.
func (c *Call) Name() string { return string(c.method.desc.FullName()) }

// Asked is a call that another service serves, for its Access to be decided here.
func Asked(name string, target Target) (*Call, error) {
	found, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(name))
	desc, ok := found.(protoreflect.MethodDescriptor)
	if err != nil || !ok {
		return nil, fmt.Errorf("the contract has no route %q", name)
	}
	return &Call{Target: target, method: newMethod(desc)}, nil
}

func New(o Options) *Server {
	compress, err := gzhttp.NewWrapper(gzhttp.ContentTypes([]string{"application/json"}), gzhttp.EnableZstd(false))
	if err != nil {
		panic(err)
	}
	s := &Server{Options: o, mux: http.NewServeMux(), compress: compress, methods: map[string][]*method{}}
	none := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Request-Id", ids.New("req"))
		apierror.Write(w, apierror.NotFound("no route %s %s", r.Method, r.URL.Path))
	})
	s.mux.Handle("/", none)
	s.Handler = server.Exact(s.mux, none)
	return s
}

// Patterns are the routes of the server, for the mux that it shares with others.
func (s *Server) Patterns() []string { return slices.Sorted(maps.Keys(s.methods)) }

// Part is a service with only those of its methods that a server has.
func Part(service grpc.ServiceDesc, has func(name string) bool) *grpc.ServiceDesc {
	service.Methods = slices.Clone(service.Methods)
	service.Methods = slices.DeleteFunc(service.Methods, func(m grpc.MethodDesc) bool { return !has(m.MethodName) })
	service.Streams = slices.Clone(service.Streams)
	service.Streams = slices.DeleteFunc(service.Streams, func(m grpc.StreamDesc) bool { return !has(m.StreamName) })
	return &service
}

// RegisterService adds a route for each method of a generated service.
func (s *Server) RegisterService(desc *grpc.ServiceDesc, impl any) {
	found, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(desc.ServiceName))
	if err != nil {
		panic(err)
	}
	methods := found.(protoreflect.ServiceDescriptor).Methods()
	for _, m := range desc.Methods {
		s.add(methods.ByName(protoreflect.Name(m.MethodName)), func(ctx context.Context, c *Call) error {
			decode := func(in any) error {
				if c.refused = c.decode(in); errors.Is(c.refused, errUnread) {
					return c.refused
				}
				return nil
			}
			answer := func(ctx context.Context, in any, _ *grpc.UnaryServerInfo, run grpc.UnaryHandler) (any, error) {
				if c.refused != nil {
					run = func(context.Context, any) (any, error) { return nil, c.refused }
				}
				return nil, s.answer(ctx, c, in.(proto.Message), run)
			}
			_, err := m.Handler(impl, ctx, decode, answer)
			return err
		})
	}
	for _, m := range desc.Streams {
		s.add(methods.ByName(protoreflect.Name(m.StreamName)), func(ctx context.Context, c *Call) error {
			return s.stream(ctx, c, func(st grpc.ServerStream) error { return m.Handler(impl, st) })
		})
	}
}

var restOfPath = regexp.MustCompile(`\{(\w+)=\*\*\}`)

func (s *Server) add(desc protoreflect.MethodDescriptor, run func(context.Context, *Call) error) {
	m := newMethod(desc)
	m.run = run
	m.serve = func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, m) }
	if !desc.IsStreamingClient() {
		m.serve = s.compress(m.serve)
	}
	pattern := m.verb + " " + restOfPath.ReplaceAllString(m.path, "{$1...}")
	if s.methods[pattern] = append(s.methods[pattern], m); len(s.methods[pattern]) == 1 {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { s.pick(r).serve(w, r) })
	}
}

// pick is the method of a pattern. Two methods share one when the caller chooses with Accept whether the
// answer streams.
func (s *Server) pick(r *http.Request) *method {
	streams := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	methods := s.methods[r.Pattern]
	for _, m := range methods {
		if m.desc.IsStreamingServer() == streams {
			return m
		}
	}
	return methods[0]
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, m *method) {
	c := &Call{RequestID: ids.New("req"), server: s, method: m, w: w, r: r, receipt: receipt{seed: newSeed()},
		message: m.options.GetByMessageId()}
	c.Target = Target{Project: c.Param("project_id"), Agent: c.Param("agent_id"), Session: c.Param("session_id")}
	w.Header().Set("Request-Id", c.RequestID)
	ctx := context.WithValue(r.Context(), callKey{}, c)
	if err := s.run(ctx, c); err != nil {
		s.fail(ctx, c, err)
	}
}

func (s *Server) run(ctx context.Context, c *Call) error {
	if c.method.desc.IsStreamingClient() {
		bearerOf(c.r)
	}
	if err := s.Access.Authenticate(ctx, c, c.r.Header); err != nil {
		return err
	}
	key := c.r.Header.Get("Idempotency-Key")
	if key != "" && c.method.verb != http.MethodGet && !c.message && !validKey.MatchString(key) {
		return apierror.Invalid("Idempotency-Key", "a key is 1 to 255 printable ASCII characters")
	}
	if !c.Creates() {
		if err := s.Access.Authorize(ctx, c); err != nil {
			return err
		}
	}
	return c.method.run(ctx, c)
}

func (s *Server) answer(ctx context.Context, c *Call, in proto.Message, run grpc.UnaryHandler) error {
	var out reply
	var err error
	if c.method.verb == http.MethodGet || c.method.options.GetNoReceipt() || c.message {
		var msg any
		if msg, err = run(ctx, in); err == nil && !c.started {
			out, err = c.reply(msg)
		}
	} else {
		out, err = s.write(ctx, c, in, run)
	}
	if err != nil || c.started {
		return err
	}
	if out.replayed {
		c.w.Header().Set("Idempotent-Replayed", "true")
	}
	if out.body != nil {
		c.w.Header().Set("Content-Type", "application/json")
	}
	c.w.WriteHeader(out.status)
	_, err = c.w.Write(out.body)
	return err
}

type reply struct {
	status   int
	body     []byte
	replayed bool
}

func (c *Call) reply(msg any) (reply, error) {
	if _, ok := msg.(*emptypb.Empty); ok {
		if c.method.verb == http.MethodDelete {
			return reply{status: http.StatusNoContent}, nil
		}
		return reply{status: http.StatusAccepted}, nil
	}
	b, err := corejson.Marshal(msg.(proto.Message))
	return reply{status: http.StatusOK, body: b}, err
}

// fail answers with an error, and logs what the caller is not told of one that is ours. That a read ends when
// its caller leaves is none. A file that has begun must not look whole.
func (s *Server) fail(ctx context.Context, c *Call, err error) {
	e := AsError(err)
	left := ctx.Err() != nil && c.Tx == nil
	if e.Status >= http.StatusInternalServerError && err.Error() != e.Error() && !left {
		s.Log.ErrorContext(ctx, "request failed", "request_id", c.RequestID, "method", c.method.desc.Name(),
			"path", c.r.URL.Path, "error", err)
	}
	if !c.started {
		apierror.Write(c.w, e)
	} else if !c.method.desc.IsStreamingServer() {
		panic(http.ErrAbortHandler)
	}
}

const foreignKeyViolation = "23503"

// noAnswer are the codes of a call to another service that has not said what became of it, or that is still too old
// to know the call.
var noAnswer = []codes.Code{codes.Unavailable, codes.Canceled, codes.DeadlineExceeded, codes.Aborted, codes.Unimplemented}

// AsError is what a caller of the API sees of an error.
func AsError(err error) *apierror.Error {
	if e, ok := apierror.Of(err); ok {
		return e
	}
	var large *http.MaxBytesError
	var db *pgconn.PgError
	switch {
	case errors.As(err, &large):
		return apierror.TooLarge("the body is more than %d bytes", large.Limit)
	case errors.As(err, &db) && db.Code == foreignKeyViolation:
		return apierror.NotFound("the project no longer exists")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return apierror.Unavailable("disconnected", "the request did not finish in time")
	case slices.Contains(noAnswer, status.Code(err)):
		return apierror.Unavailable("disconnected", "the service is unavailable; retry later")
	}
	return apierror.Internal()
}
