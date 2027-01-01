// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"context"
	"errors"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/route"
)

// A look brings a stream up to date with one thing that it shows. more says to look again at once.
type look func(ctx context.Context) (more bool, err error)

// A source waits until there may be something new, and gives the look at it.
type source func(ctx context.Context) look

func told(signal <-chan struct{}, poll time.Duration, l look) source {
	return func(ctx context.Context) look {
		select {
		case <-ctx.Done():
		case <-signal:
		case <-time.After(poll):
		}
		return l
	}
}

type stream[F any] = grpc.ServerStreamingServer[F]

type frames[F any] interface {
	*F
	proto.Message
}

// watch serves a stream: the first looks in their order, then the look of each source when there may be
// something new. It ends when the client leaves, when its token does, or when what it shows is deleted. The
// looks run one after the other.
func watch[F any, P frames[F]](out stream[F], first []look, sources ...source) error {
	ctx, cancel := context.WithCancel(out.Context())
	defer cancel()
	run := func(l look) error {
		for {
			if more, err := l(ctx); err != nil || !more {
				return err
			}
		}
	}
	err := out.SendHeader(nil)
	for ; err == nil && len(first) > 0; first = first[1:] {
		err = run(first[0])
	}
	due := make(chan look)
	for _, next := range sources {
		go func() {
			for ctx.Err() == nil {
				l := next(ctx)
				select {
				case due <- l:
				case <-ctx.Done():
				}
			}
		}()
	}
	for err == nil {
		select {
		case l := <-due:
			err = run(l)
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	switch {
	case errors.Is(context.Cause(ctx), route.ErrExpired):
		return out.Send(end[F, P]("token_expired"))
	case errors.Is(err, eventstore.ErrDeleted):
		return out.Send(end[F, P]("deleted"))
	}
	return err
}

func end[F any, P frames[F]](reason string) *F {
	out := P(new(F))
	held := out.ProtoReflect().Mutable(out.ProtoReflect().Descriptor().Fields().ByName("end")).Message()
	held.Set(held.Descriptor().Fields().ByName("reason"), protoreflect.ValueOfString(reason))
	return out
}

// send sends a message in the case of a frame that holds its type.
func send[F any, P frames[F]](out stream[F], held proto.Message) error {
	f, m := P(new(F)), held.ProtoReflect()
	for i, fields := 0, f.ProtoReflect().Descriptor().Fields(); i < fields.Len(); i++ {
		if fd := fields.Get(i); fd.Message() == m.Descriptor() {
			f.ProtoReflect().Set(fd, protoreflect.ValueOfMessage(m))
		}
	}
	return out.Send(f)
}
