// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// spanIDShape is a request id the registry made: its span id for the
// request.
var spanIDShape = regexp.MustCompile(`^[0-9a-f]{16}$`)

// logged is a server on a registry of its own, with tokens of each role,
// whose log is written to logs in the given format ("text" or "json"). Its
// requests are served by calling it directly, so that a request's lines
// are all written by the time the call returns.
func logged(t *testing.T, format string, cfg server.Config) (in *regtest.Instance, h *server.Server, logs *regtest.LogBuffer) {
	t.Helper()
	in = regtest.Start(t, server.Config{})
	logs = &regtest.LogBuffer{}
	opts := &slog.HandlerOptions{Level: slog.LevelDebug}
	cfg.Logger = slog.New(slog.NewTextHandler(logs, opts))
	if format == "json" {
		cfg.Logger = slog.New(slog.NewJSONHandler(logs, opts))
	}
	h = server.New(in.Reg, cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = h.Shutdown(ctx)
	})
	return in, h, logs
}

// call serves one request on h and returns the answer.
func call(h http.Handler, method, path, token, body string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	for k, v := range header {
		req.Header[k] = v
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// jsonLines are the lines of a JSON log, decoded.
func jsonLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			t.Fatalf("a log line is not JSON (%v): %s", err, line)
		}
		out = append(out, doc)
	}
	return out
}

// Every answer names its request id, successes, refusals and errors alike,
// on the registry API and on the Hugging Face routes; a proxy's own id is
// answered back.
func TestEveryAnswerNamesItsRequestID(t *testing.T) {
	t.Parallel()
	in, h, _ := logged(t, "text", server.Config{AnonymousRead: true})
	tests := []struct {
		name       string
		method     string
		path       string
		token      string
		header     http.Header
		wantStatus int
		wantID     string // empty: one the registry made
	}{
		{"health check", http.MethodGet, "/healthz", "", nil, http.StatusOK, ""},
		{"registry API, found", http.MethodGet, "/api/v1/repos", in.Read, nil, http.StatusOK, ""},
		{"registry API, not found", http.MethodGet, "/api/v1/repos/acme/missing", in.Read, nil, http.StatusNotFound, ""},
		{"registry API, refused", http.MethodGet, "/api/v1/tokens", "", nil, http.StatusUnauthorized, ""},
		{"Hugging Face model info, not found", http.MethodGet, "/api/models/acme/missing/revision/main", "", nil, http.StatusNotFound, ""},
		{"Hugging Face download, not found", http.MethodHead, "/acme/missing/resolve/main/config.json", "", nil, http.StatusNotFound, ""},
		{"Hugging Face upload, refused", http.MethodPost, "/api/repos/create", "", nil, http.StatusUnauthorized, ""},
		{"web UI", http.MethodGet, "/", "", nil, http.StatusOK, ""},
		{"a path that is nothing", http.MethodGet, "/a/b/c", "", nil, http.StatusNotFound, ""},
		{"a proxy's request id", http.MethodGet, "/healthz", "", http.Header{"X-Request-Id": {"9f1c2b7e-1d2a-4c51-9a8e-3b1f0c6d7e21"}}, http.StatusOK, "9f1c2b7e-1d2a-4c51-9a8e-3b1f0c6d7e21"},
		{"a request id that is not taken", http.MethodGet, "/healthz", "", http.Header{"X-Request-Id": {"has space"}}, http.StatusOK, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := call(h, tc.method, tc.path, tc.token, "", tc.header)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			got := rec.Result().Header.Values("X-Request-Id")
			if len(got) != 1 {
				t.Fatalf("X-Request-Id is %q, want one value", got)
			}
			if tc.wantID != "" && got[0] != tc.wantID {
				t.Fatalf("X-Request-Id is %q, want the caller's %q", got[0], tc.wantID)
			}
			if tc.wantID == "" && !spanIDShape.MatchString(got[0]) {
				t.Fatalf("X-Request-Id is %q, want one the registry made", got[0])
			}
		})
	}
}

// Two requests served at the same time each log their own ids, and never
// the other's.
func TestConcurrentRequestsDoNotMixTheirIDs(t *testing.T) {
	t.Parallel()
	in, h, logs := logged(t, "json", server.Config{})
	const n = 8
	answered := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			rec := call(h, http.MethodPost, "/api/v1/tokens", in.Admin, fmt.Sprintf(`{"name":"ci-%d","role":"read"}`, i),
				http.Header{"X-Request-Id": {fmt.Sprintf("req-%d", i)}})
			if rec.Code != http.StatusCreated {
				t.Errorf("token %d: status %d: %s", i, rec.Code, rec.Body.String())
			}
			answered[i] = rec.Header().Get("X-Request-Id")
		})
	}
	wg.Wait()
	seen := 0
	for _, line := range jsonLines(t, logs.String()) {
		if line["msg"] != "token created" {
			continue
		}
		seen++
		var i int
		if _, err := fmt.Sscanf(line["name"].(string), "ci-%d", &i); err != nil {
			t.Fatalf("an unexpected token in %v", line)
		}
		if want := fmt.Sprintf("req-%d", i); line["request_id"] != want || answered[i] != want {
			t.Errorf("token ci-%d was logged with request_id %v and answered with %q, want %s", i, line["request_id"], answered[i], want)
		}
		if line["trace_id"] == nil || line["span_id"] == nil {
			t.Errorf("the line lacks trace_id or span_id: %v", line)
		}
	}
	if seen != n {
		t.Fatalf("%d tokens were logged, want %d:\n%s", seen, n, logs.String())
	}
}

// A caller that sends W3C trace context finds the registry's lines for
// its trace under trace_id; span_id is the registry's own.
func TestATraceparentNamesTheTraceOfTheLines(t *testing.T) {
	t.Parallel()
	const (
		trace  = "4bf92f3577b34da6a3ce929d0e0e4736"
		parent = "00f067aa0ba902b7"
	)
	in, h, logs := logged(t, "json", server.Config{})
	rec := call(h, http.MethodPost, "/api/v1/tokens", in.Admin, `{"name":"traced","role":"read"}`,
		http.Header{"Traceparent": {"00-" + trace + "-" + parent + "-01"}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	lines := jsonLines(t, logs.String())
	if len(lines) == 0 {
		t.Fatal("nothing was logged")
	}
	for _, line := range lines {
		if line["trace_id"] != trace {
			t.Errorf("trace_id %v, want the caller's %s", line["trace_id"], trace)
		}
		if span, _ := line["span_id"].(string); !spanIDShape.MatchString(span) || span == parent {
			t.Errorf("span_id %v is not one the registry made", line["span_id"])
		}
		if line["request_id"] != rec.Header().Get("X-Request-Id") {
			t.Errorf("request_id %v, but the answer named %s", line["request_id"], rec.Header().Get("X-Request-Id"))
		}
	}
}

// Nothing secret, and nothing a caller sent that the registry did not
// accept, reaches the log: not the token a request carried, not the token
// it created, and not a hostile X-Request-Id or traceparent, in either
// format.
func TestHostileHeadersAndTokensStayOutOfTheLog(t *testing.T) {
	t.Parallel()
	const (
		forged      = "msg=forged-line"
		hostileHead = "3e5f1c0a9b7d4e2f8a6c5b4d3e2f1a0b" // a trace id that is only in the hostile traceparent
	)
	hostile := http.Header{
		"X-Request-Id": {"abc\n" + forged + "\r\x00\x1b[31m" + strings.Repeat("x", 10_000)},
		"Traceparent":  {"00-" + hostileHead + "-00f067aa0ba902b7-01\n" + forged},
	}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			in, h, logs := logged(t, format, server.Config{})
			rec := call(h, http.MethodPost, "/api/v1/tokens", in.Admin, `{"name":"hostile","role":"write"}`, hostile)
			if rec.Code != http.StatusCreated {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			var created struct{ Token string }
			if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Token == "" {
				t.Fatalf("no token in %s (%v)", rec.Body.String(), err)
			}
			got := logs.String()
			if !strings.Contains(got, "token created") {
				t.Fatalf("the request was not logged:\n%s", got)
			}
			for what, secret := range map[string]string{
				"the admin token": in.Admin, "the created token": created.Token, "Authorization": "Bearer",
				"the hostile request id": forged, "the hostile trace id": hostileHead, "the hostile padding": strings.Repeat("x", 100),
			} {
				if strings.Contains(got, secret) {
					t.Errorf("the log has %s:\n%s", what, got)
				}
			}
			if id := rec.Header().Get("X-Request-Id"); !spanIDShape.MatchString(id) || !strings.Contains(got, id) {
				t.Errorf("the answer's X-Request-Id %q is not one the registry made, or is not in the log:\n%s", id, got)
			}
		})
	}
}
