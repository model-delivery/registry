// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// A line logged with a context that carries ids has them after its own
// attributes; a line without them is exactly what it was.
func TestContextHandlerAddsTheIDsInTheContext(t *testing.T) {
	t.Parallel()
	ids := logIDs{request: "0af7651916cd43dd", trace: "4bf92f3577b34da6a3ce929d0e0e4736", span: "0af7651916cd43dd"}
	tests := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"no ids", context.Background(), `level=INFO msg=hello repo=acme/tiny` + "\n"},
		{"all ids", context.WithValue(context.Background(), logIDsKey{}, ids),
			`level=INFO msg=hello repo=acme/tiny request_id=0af7651916cd43dd trace_id=4bf92f3577b34da6a3ce929d0e0e4736 span_id=0af7651916cd43dd` + "\n"},
		{"a job's: no span", context.WithValue(context.Background(), logIDsKey{}, logIDs{request: ids.request, trace: ids.trace}),
			`level=INFO msg=hello repo=acme/tiny request_id=0af7651916cd43dd trace_id=4bf92f3577b34da6a3ce929d0e0e4736` + "\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			log := withContextIDs(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{
				// No time, so that the line can be compared whole.
				ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
					if a.Key == slog.TimeKey {
						return slog.Attr{}
					}
					return a
				},
			})))
			log.InfoContext(tc.ctx, "hello", "repo", "acme/tiny")
			if got := out.String(); got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// A logger made from the wrapped one with With keeps adding the ids, and
// wrapping twice adds them once.
func TestContextHandlerSurvivesWithAndIsAppliedOnce(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	log := withContextIDs(withContextIDs(slog.New(slog.NewJSONHandler(&out, nil)))).With("component", "test")
	ctx := context.WithValue(context.Background(), logIDsKey{}, logIDs{request: "r1"})
	log.InfoContext(ctx, "hello")
	got := out.String()
	if n := strings.Count(got, `"request_id":"r1"`); n != 1 || !strings.Contains(got, `"component":"test"`) {
		t.Fatalf("the line has request_id %d times, want once, with the logger's own attribute:\n%s", n, got)
	}
}

// traceparent is read as W3C Trace Context says, and anything it does not
// accept is ignored.
func TestParseTraceparent(t *testing.T) {
	t.Parallel()
	const (
		trace  = "4bf92f3577b34da6a3ce929d0e0e4736"
		parent = "00f067aa0ba902b7"
		valid  = "00-" + trace + "-" + parent + "-01"
	)
	tests := []struct {
		name   string
		values []string
		ok     bool
	}{
		{"valid, sampled", []string{valid}, true},
		{"valid, not sampled", []string{"00-" + trace + "-" + parent + "-00"}, true},
		{"absent", nil, false},
		{"empty", []string{""}, false},
		{"two headers", []string{valid, valid}, false},
		{"version 00 with more after it", []string{valid + "-what"}, false},
		{"version 00 one short", []string{valid[:54]}, false},
		{"a later version, as long", []string{"01-" + trace + "-" + parent + "-01"}, true},
		{"a later version with a field after it", []string{"cc-" + trace + "-" + parent + "-01-what-the-future-will-be-like"}, true},
		{"a later version with text run on", []string{"cc-" + trace + "-" + parent + "-01what"}, false},
		{"version ff", []string{"ff-" + trace + "-" + parent + "-01"}, false},
		{"version not hex", []string{"0x-" + trace + "-" + parent + "-01"}, false},
		{"trace id all zero", []string{"00-00000000000000000000000000000000-" + parent + "-01"}, false},
		{"parent id all zero", []string{"00-" + trace + "-0000000000000000-01"}, false},
		{"upper-case trace id", []string{"00-" + strings.ToUpper(trace) + "-" + parent + "-01"}, false},
		{"upper-case parent id", []string{"00-" + trace + "-00F067AA0BA902B7-01"}, false},
		{"upper-case flags", []string{"00-" + trace + "-" + parent + "-0A"}, false},
		{"trace id short", []string{"00-" + trace[1:] + "-" + parent + "-01-"}, false},
		{"trace id not hex", []string{"00-" + "g" + trace[1:] + "-" + parent + "-01"}, false},
		{"parent id not hex", []string{"00-" + trace + "-" + "z" + parent[1:] + "-01"}, false},
		{"separators wrong", []string{"00_" + trace + "_" + parent + "_01"}, false},
		{"flags not hex", []string{"00-" + trace + "-" + parent + "-0g"}, false},
		{"spaces around", []string{" " + valid + " "}, false},
		{"a newline in it", []string{"00-" + trace + "-" + parent + "-0\n"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotTrace, gotParent, ok := parseTraceparent(tc.values)
			if ok != tc.ok {
				t.Fatalf("%q: ok %v, want %v", tc.values, ok, tc.ok)
			}
			if ok && (gotTrace != trace || gotParent != parent) {
				t.Fatalf("%q: trace %q parent %q, want %q and %q", tc.values, gotTrace, gotParent, trace, parent)
			}
			if !ok && (gotTrace != "" || gotParent != "") {
				t.Fatalf("%q: refused, but returned %q and %q", tc.values, gotTrace, gotParent)
			}
		})
	}
}

// A request's ids: the caller's trace when its traceparent is valid and a
// new one otherwise, a new span every time, and the caller's X-Request-Id
// only when it is short and plain.
func TestRequestIDs(t *testing.T) {
	t.Parallel()
	const (
		trace  = "4bf92f3577b34da6a3ce929d0e0e4736"
		parent = "00f067aa0ba902b7"
	)
	tests := []struct {
		name          string
		header        http.Header
		wantTrace     string // empty: a new one
		wantParent    string
		wantRequestID string // empty: the span id
	}{
		{"nothing sent", http.Header{}, "", "", ""},
		{"a valid traceparent", http.Header{"Traceparent": {"00-" + trace + "-" + parent + "-01"}}, trace, parent, ""},
		{"a malformed traceparent", http.Header{"Traceparent": {"00-" + trace + "-" + parent}}, "", "", ""},
		{"a proxy's request id", http.Header{"X-Request-Id": {"9f1c2b7e-1d2a-4c51-9a8e-3b1f0c6d7e21"}}, "", "", "9f1c2b7e-1d2a-4c51-9a8e-3b1f0c6d7e21"},
		{"the longest request id taken", http.Header{"X-Request-Id": {strings.Repeat("a", maxRequestIDLen)}}, "", "", strings.Repeat("a", maxRequestIDLen)},
		{"a request id too long", http.Header{"X-Request-Id": {strings.Repeat("a", maxRequestIDLen+1)}}, "", "", ""},
		{"a request id with a newline", http.Header{"X-Request-Id": {"abc\nlevel=ERROR"}}, "", "", ""},
		{"a request id with a space", http.Header{"X-Request-Id": {"abc def"}}, "", "", ""},
		{"a request id with a quote", http.Header{"X-Request-Id": {`abc"def`}}, "", "", ""},
		{"a request id not ASCII", http.Header{"X-Request-Id": {"abcé"}}, "", "", ""},
		{"two request ids", http.Header{"X-Request-Id": {"one", "two"}}, "", "", ""},
		{"an empty request id", http.Header{"X-Request-Id": {""}}, "", "", ""},
	}
	hex16, hex32 := regexp.MustCompile(`^[0-9a-f]{16}$`), regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ids, gotParent := requestIDs(tc.header)
			if !hex16.MatchString(ids.span) || allZero(ids.span) {
				t.Errorf("span id %q is not 16 hex digits", ids.span)
			}
			if !hex32.MatchString(ids.trace) || allZero(ids.trace) {
				t.Errorf("trace id %q is not 32 hex digits", ids.trace)
			}
			if tc.wantTrace != "" && ids.trace != tc.wantTrace {
				t.Errorf("trace id %q, want the caller's %q", ids.trace, tc.wantTrace)
			}
			if tc.wantTrace == "" && ids.trace == trace {
				t.Errorf("trace id is the caller's, from a header that was not valid")
			}
			if gotParent != tc.wantParent {
				t.Errorf("parent %q, want %q", gotParent, tc.wantParent)
			}
			want := tc.wantRequestID
			if want == "" {
				want = ids.span
			}
			if ids.request != want {
				t.Errorf("request id %q, want %q", ids.request, want)
			}
			again, _ := requestIDs(tc.header)
			if again.span == ids.span {
				t.Errorf("two requests have the same span id %q", ids.span)
			}
		})
	}
}

// A pull-through job that outlives the request that started it logs with
// that request's request_id and trace_id, copied: the request's context,
// its cancellation and its other values do not reach the job.
func TestAJobKeepsTheIDsOfItsRequestButNotItsContext(t *testing.T) {
	t.Parallel()
	logs := &lockedBuffer{}
	p := newPuller(nil, nil, nil, 0, withContextIDs(slog.New(slog.NewJSONHandler(logs, nil))))
	lifetime, stop := context.WithCancel(context.Background())
	defer stop()
	p.ctx = lifetime

	type marker struct{}
	ids := logIDs{request: "req-1", trace: "4bf92f3577b34da6a3ce929d0e0e4736", span: "00f067aa0ba902b7"}
	request, hangUp := context.WithCancel(context.WithValue(withLogIDs(context.Background(), ids), marker{}, "the request's"))

	started, release := make(chan struct{}), make(chan struct{})
	var sawMarker any
	var sawErr error
	waited := make(chan error, 1)
	go func() {
		waited <- p.share(request, "acme/tiny@main:big.bin", func(ctx context.Context) error {
			close(started)
			<-release
			sawMarker, sawErr = ctx.Value(marker{}), ctx.Err()
			p.log.InfoContext(ctx, "the job is done")
			return nil
		})
	}()
	<-started
	hangUp() // the client goes away
	if err := <-waited; err == nil {
		t.Fatal("the request was answered as if the job had finished")
	}
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := p.wait(ctx); err != nil {
		t.Fatal(err)
	}

	if sawErr != nil || sawMarker != nil {
		t.Fatalf("the job saw the request's context: err %v, value %v", sawErr, sawMarker)
	}
	got := logs.String()
	for _, want := range []string{`"msg":"the job is done"`, `"request_id":"req-1"`, `"trace_id":"4bf92f3577b34da6a3ce929d0e0e4736"`} {
		if !strings.Contains(got, want) {
			t.Errorf("the job's line lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "span_id") {
		t.Errorf("the job's line has the request's span:\n%s", got)
	}
}

// lockedBuffer is a log destination that goroutines may write to while the
// test reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
