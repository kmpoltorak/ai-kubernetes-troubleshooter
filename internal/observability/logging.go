// Package observability provides structured logging, metrics and tracing.
package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"

	"go.opentelemetry.io/otel/trace"

	"github.com/kmpoltorak/ai-kubernetes-troubleshooter/internal/redact"
)

type ctxKey int

const (
	requestIDKey ctxKey = iota
	traceIDKey
	userKey
)

// WithRequestIDs returns a context carrying the request and trace IDs that
// every log record written with that context will include.
func WithRequestIDs(ctx context.Context, requestID, traceID string) context.Context {
	ctx = context.WithValue(ctx, requestIDKey, requestID)
	return context.WithValue(ctx, traceIDKey, traceID)
}

func RequestID(ctx context.Context) string {
	s, _ := ctx.Value(requestIDKey).(string)
	return s
}

// WithUser records only an identity returned by the authentication service.
func WithUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, userKey, user)
}

// NewLogger returns a JSON logger that adds request_id and trace_id from the
// context of each record. Use the *Context logging methods to benefit.
func NewLogger(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(contextHandler{slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: maskAttr})})
}

type contextHandler struct{ slog.Handler }

func (h contextHandler) Handle(ctx context.Context, r slog.Record) error {
	if id, ok := ctx.Value(requestIDKey).(string); ok {
		r.AddAttrs(slog.String("request_id", id))
	}
	if span := trace.SpanContextFromContext(ctx); span.IsValid() {
		r.AddAttrs(slog.String("trace_id", span.TraceID().String()))
	} else if id, ok := ctx.Value(traceIDKey).(string); ok {
		r.AddAttrs(slog.String("trace_id", id))
	}
	if user, ok := ctx.Value(userKey).(string); ok {
		r.AddAttrs(slog.String("user_id", user))
	}
	return h.Handler.Handle(ctx, r)
}

func (h contextHandler) WithAttrs(a []slog.Attr) slog.Handler {
	return contextHandler{h.Handler.WithAttrs(a)}
}

func (h contextHandler) WithGroup(name string) slog.Handler {
	return contextHandler{h.Handler.WithGroup(name)}
}

func maskAttr(_ []string, a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(redact.Field(a.Key, a.Value.String()))
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok {
			a.Value = slog.StringValue(redact.Field(a.Key, fmt.Sprint(err)))
			return a
		}
		raw, err := json.Marshal(map[string]any{a.Key: a.Value.Any()})
		if err == nil {
			raw, err = redact.JSON(raw)
		}
		if err != nil {
			a.Value = slog.StringValue("[UNAVAILABLE]")
			return a
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			a.Value = slog.StringValue("[UNAVAILABLE]")
			return a
		}
		a.Value = slog.AnyValue(fields[a.Key])
	}
	return a
}
