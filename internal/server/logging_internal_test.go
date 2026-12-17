// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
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
