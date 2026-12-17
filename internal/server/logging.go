// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"time"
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
	// keyParentSpanID is the caller's span, from its traceparent. Only the
	// access line has it.
	keyParentSpanID = "parent_span_id"
)

// logIDs are the ids a log line carries. Each is empty when it does not
// apply, and an empty one is left off the line.
type logIDs struct {
	request string // request_id
	trace   string // trace_id
	span    string // span_id
}

type logIDsKey struct{}

// withLogIDs returns ctx carrying ids, for contextHandler to add to the
// lines logged with it.
func withLogIDs(ctx context.Context, ids logIDs) context.Context {
	if ids == (logIDs{}) {
		return ctx
	}
	return context.WithValue(ctx, logIDsKey{}, ids)
}

// jobIDs is what a job started by the request whose context is ctx logs
// with: the request's request_id and trace_id, copied, so that the job
// does not hold the request's context, which ends when it is answered. The
// span is the request's and is not the job's, so it is left out.
func jobIDs(ctx context.Context) logIDs {
	ids := logIDsFrom(ctx)
	return logIDs{request: ids.request, trace: ids.trace}
}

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

// ---- the ids of a request ----

// The headers a request's ids come in and go out in.
const (
	// headerRequestID is answered on every response with the request's id,
	// for a user to quote. A caller (a proxy in front, usually) may send
	// one; it is used when requestIDOK accepts it.
	headerRequestID = "X-Request-Id"
	// headerTraceparent is W3C Trace Context's. It is read, never sent.
	headerTraceparent = "Traceparent"
)

// maxRequestIDLen is the longest X-Request-Id the registry takes from a
// caller. A UUID is 36 characters.
const maxRequestIDLen = 64

// requestIDs makes the ids of a request:
//
//   - trace_id is the trace the caller's valid traceparent names, or else a
//     new one, so that every request's lines carry one.
//   - span_id is new for every request: the registry's own handling of it.
//   - request_id is the caller's X-Request-Id when requestIDOK accepts it,
//     and otherwise the span id. Either way it is one id per request.
//
// parent is the span id the caller's traceparent names, empty without one.
func requestIDs(h http.Header) (ids logIDs, parent string) {
	ids.span = newID(8)
	if trace, from, ok := parseTraceparent(h.Values(headerTraceparent)); ok {
		ids.trace, parent = trace, from
	} else {
		ids.trace = newID(16)
	}
	ids.request = ids.span
	if v := h.Values(headerRequestID); len(v) == 1 && requestIDOK(v[0]) {
		ids.request = v[0]
	}
	return ids, parent
}

// requestIDOK reports whether a caller's X-Request-Id is used as it is: 1
// to maxRequestIDLen letters, digits, '-', '_' or '.'. It ends up in log
// lines and is caller-controlled, so anything else is replaced, not
// cleaned.
func requestIDOK(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for i := range len(id) {
		switch c := id[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

// parseTraceparent reads a traceparent header as W3C Trace Context level 1
// says to, and returns its trace id and parent id. Anything it does not
// accept is ignored (ok is false), never refused: the request goes on as if
// the header were not there.
//
// The header is version-traceid-parentid-flags, all lower-case hex: the
// version 2 digits and not ff, the trace id 32 and not all zero, the parent
// id 16 and not all zero, the flags 2. Version 00 is exactly that long. A
// later version may add fields after another '-', which are not read. More
// than one header is not one traceparent, and is ignored too.
func parseTraceparent(values []string) (trace, parent string, ok bool) {
	if len(values) != 1 {
		return "", "", false
	}
	const length = 2 + 1 + 32 + 1 + 16 + 1 + 2 // 55
	h := values[0]
	if len(h) < length || h[2] != '-' || h[35] != '-' || h[52] != '-' {
		return "", "", false
	}
	version, trace, parent, flags := h[0:2], h[3:35], h[36:52], h[53:55]
	switch {
	case !lowerHex(version) || version == "ff",
		version == "00" && len(h) != length,
		version != "00" && len(h) > length && h[length] != '-',
		!lowerHex(trace) || allZero(trace),
		!lowerHex(parent) || allZero(parent),
		!lowerHex(flags):
		return "", "", false
	}
	return trace, parent, true
}

// lowerHex reports whether s is only the digits 0-9 and a-f.
func lowerHex(s string) bool {
	for i := range len(s) {
		if c := s[i]; ('0' > c || c > '9') && ('a' > c || c > 'f') {
			return false
		}
	}
	return true
}

func allZero(s string) bool {
	for i := range len(s) {
		if s[i] != '0' {
			return false
		}
	}
	return true
}

// newID is n random bytes in lower-case hex, never all zero: 16 bytes
// make a trace id, 8 a span id.
func newID(n int) string {
	b := make([]byte, n)
	for {
		_, _ = rand.Read(b) // never fails (crypto/rand)
		if id := hex.EncodeToString(b); !allZero(id) {
			return id
		}
	}
}

// ---- the access log ----

// requestState is what the access line of a request needs to know that is
// learnt while it is served. Only the request's own goroutine writes and
// reads it; a job a request starts copies the ids it needs (logIDs), never
// this.
type requestState struct {
	// tokenName is the name of the token the request was authenticated
	// with; empty when it presented none the registry knows. Never the
	// token.
	tokenName string
}

type requestStateKey struct{}

// noteTokenName records the name of the token a request was authenticated
// with, for its access line.
func noteTokenName(ctx context.Context, name string) {
	if st, ok := ctx.Value(requestStateKey{}).(*requestState); ok {
		st.tokenName = name
	}
}

// accessLog writes a request's access line, once it has been answered:
// what was asked, of which class of route, how it was answered, how long it
// took, and who asked, by the name of their token. The path is logged and
// the query never is: a signed upload URL carries its grant there. Health
// checks and metrics scrapes that succeed are left out, so that probes do
// not fill the log.
func (s *Server) accessLog(r *http.Request, route string, seen *statusWriter, took time.Duration, st *requestState, parent string) {
	status := seen.code()
	if route == routeProbe && status < http.StatusBadRequest {
		return
	}
	attrs := []slog.Attr{
		slog.String("method", r.Method),
		slog.String("route", route),
		slog.String("path", r.URL.Path),
		slog.Int("status", status),
		slog.Int64("bytes", seen.written),
		slog.Duration("took", took),
	}
	if st.tokenName != "" {
		attrs = append(attrs, slog.String("token_name", st.tokenName))
	}
	if parent != "" {
		attrs = append(attrs, slog.String(keyParentSpanID, parent))
	}
	s.log.LogAttrs(r.Context(), slog.LevelInfo, "request", attrs...)
}
