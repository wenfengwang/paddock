// SPDX-License-Identifier: AGPL-3.0-only

package logging

import (
	"context"
	"io"
	"log/slog"
)

type ctxKey int

const agentKey ctxKey = 0

func WithAgentID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, agentKey, id)
}

func New(w io.Writer, service string, level slog.Level) *slog.Logger {
	return NewRoot(w, level).With("service", service)
}

func NewRoot(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(contextHandler{slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})})
}

type contextHandler struct{ slog.Handler }

func (h contextHandler) Handle(ctx context.Context, r slog.Record) error {
	if v, ok := ctx.Value(agentKey).(string); ok {
		r.AddAttrs(slog.String("agent_id", v))
	}
	return h.Handler.Handle(ctx, r)
}

func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return contextHandler{h.Handler.WithAttrs(attrs)}
}

func (h contextHandler) WithGroup(name string) slog.Handler {
	return contextHandler{h.Handler.WithGroup(name)}
}
