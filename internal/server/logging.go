// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"log/slog"
)

// How log lines are tied to the work they are about.
//
// Every line the server writes goes through log/slog. What ties a line to a
// request (or to a job a request started) travels in the context.Context,
// as logIDs, and contextHandler adds it to each line written with one of
// the ...Context methods. A call site that has a request's or a job's
// context logs with it, so that its line carries the ids.

// The keys of the ids on a log line. trace_id and span_id are the names
// OpenTelemetry log pipelines look for; operators parse all of them, so
// they do not change.
const (
	keyRequestID = "request_id"
	keyTraceID   = "trace_id"
	keySpanID    = "span_id"
)

// logIDs are the ids a log line carries. Each is empty when it does not
// apply, and an empty one is left off the line.
type logIDs struct {
	request string // request_id
	trace   string // trace_id
	span    string // span_id
}

type logIDsKey struct{}

// logIDsFrom is the ids ctx carries; none when it carries none.
func logIDsFrom(ctx context.Context) logIDs {
	if ctx == nil {
		return logIDs{}
	}
	ids, _ := ctx.Value(logIDsKey{}).(logIDs)
	return ids
}

// contextHandler adds the ids in a line's context to the line, after the
// attributes the call site gave it. It is what server.New wraps the
// configured logger's handler in.
//
// The ids go wherever the line's own attributes go: a logger made with
// WithGroup would put them in its group. The server makes no such logger.
type contextHandler struct{ slog.Handler }

func (h contextHandler) Handle(ctx context.Context, r slog.Record) error {
	ids := logIDsFrom(ctx)
	if ids != (logIDs{}) {
		r = r.Clone()
		for _, a := range []slog.Attr{
			{Key: keyRequestID, Value: slog.StringValue(ids.request)},
			{Key: keyTraceID, Value: slog.StringValue(ids.trace)},
			{Key: keySpanID, Value: slog.StringValue(ids.span)},
		} {
			if a.Value.String() != "" {
				r.AddAttrs(a)
			}
		}
	}
	return h.Handler.Handle(ctx, r)
}

func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return contextHandler{h.Handler.WithAttrs(attrs)}
}

func (h contextHandler) WithGroup(name string) slog.Handler {
	return contextHandler{h.Handler.WithGroup(name)}
}

// withContextIDs is logger with contextHandler in front of its handler,
// once.
func withContextIDs(logger *slog.Logger) *slog.Logger {
	if _, wrapped := logger.Handler().(contextHandler); wrapped {
		return logger
	}
	return slog.New(contextHandler{logger.Handler()})
}
