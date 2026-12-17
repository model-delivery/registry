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
			in, h, logs := logged(t, format, server.Config{AccessLog: true})
			rec := call(h, http.MethodPost, "/api/v1/tokens?token="+in.Write, in.Admin, `{"name":"hostile","role":"write"}`, hostile)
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
				"the admin token": in.Admin, "the created token": created.Token, "the token in the query": in.Write, "Authorization": "Bearer",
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

// The access log is off unless asked for. On, each request has one line
// when it has been answered, with what was asked, how it was answered, the
// token's name and the request's ids, and never the query string. Probes
// that succeed are left out.
func TestAccessLog(t *testing.T) {
	t.Parallel()
	const (
		trace  = "4bf92f3577b34da6a3ce929d0e0e4736"
		parent = "00f067aa0ba902b7"
	)
	t.Run("off by default", func(t *testing.T) {
		t.Parallel()
		in, h, logs := logged(t, "json", server.Config{})
		call(h, http.MethodGet, "/api/v1/repos", in.Read, "", nil)
		call(h, http.MethodGet, "/api/v1/repos/acme/missing", in.Read, "", nil)
		if got := logs.String(); got != "" {
			t.Fatalf("with the access log off, reading logged:\n%s", got)
		}
	})

	in, h, logs := logged(t, "json", server.Config{AccessLog: true, AnonymousRead: true})
	tests := []struct {
		name   string
		method string
		path   string
		token  string
		header http.Header
		want   map[string]any // nil: no access line
	}{
		{"a read", http.MethodGet, "/api/v1/repos?q=secret-in-the-query", in.Read, http.Header{"X-Request-Id": {"read-1"}},
			map[string]any{"method": "GET", "route": "api", "path": "/api/v1/repos", "status": 200.0, "token_name": "read", "request_id": "read-1"}},
		{"refused, anonymous", http.MethodGet, "/api/v1/tokens", "", http.Header{"X-Request-Id": {"refused-1"}},
			map[string]any{"route": "api", "status": 401.0, "token_name": nil, "request_id": "refused-1"}},
		{"a download that is not there", http.MethodGet, "/acme/missing/resolve/main/config.json", "", http.Header{"X-Request-Id": {"download-1"}},
			map[string]any{"route": "download", "status": 404.0, "request_id": "download-1"}},
		{"traced", http.MethodGet, "/api/v1/repos", in.Read, http.Header{"X-Request-Id": {"traced-1"}, "Traceparent": {"00-" + trace + "-" + parent + "-01"}},
			map[string]any{"request_id": "traced-1", "trace_id": trace, "parent_span_id": parent}},
		{"a health check", http.MethodGet, "/healthz", "", http.Header{"X-Request-Id": {"probe-1"}}, nil},
		{"a metrics scrape", http.MethodGet, "/metrics", in.Read, http.Header{"X-Request-Id": {"probe-2"}}, nil},
	}
	for _, tc := range tests {
		call(h, tc.method, tc.path, tc.token, "", tc.header)
	}
	byID := map[string]map[string]any{}
	for _, line := range jsonLines(t, logs.String()) {
		if line["msg"] != "request" {
			continue
		}
		id, _ := line["request_id"].(string)
		if byID[id] != nil {
			t.Errorf("request %s has two access lines", id)
		}
		byID[id] = line
	}
	for _, tc := range tests {
		id := tc.header.Get("X-Request-Id")
		line := byID[id]
		switch {
		case tc.want == nil && line != nil:
			t.Errorf("%s: logged %v, want no access line", tc.name, line)
		case tc.want != nil && line == nil:
			t.Errorf("%s: no access line", tc.name)
		}
		if line == nil {
			continue
		}
		for k, want := range tc.want {
			if line[k] != want {
				t.Errorf("%s: %s is %v, want %v", tc.name, k, line[k], want)
			}
		}
		for _, k := range []string{"bytes", "took", "trace_id", "span_id"} {
			if line[k] == nil {
				t.Errorf("%s: the access line has no %s: %v", tc.name, k, line)
			}
		}
	}
	if got := logs.String(); strings.Contains(got, "secret-in-the-query") || strings.Contains(got, in.Read) {
		t.Errorf("the access log has the query string or the token:\n%s", got)
	}
	// Only the access line names the caller's span.
	if n := strings.Count(logs.String(), parent); n != 1 {
		t.Errorf("the caller's span id is in %d lines, want the access line only:\n%s", n, logs.String())
	}
	// A failed probe is logged: a scraper with no token, on a private registry.
	_, private, privateLogs := logged(t, "text", server.Config{AccessLog: true})
	if rec := call(private, http.MethodGet, "/metrics", "", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("an anonymous scrape of a private registry: %d", rec.Code)
	}
	if got := privateLogs.String(); !strings.Contains(got, `msg=request method=GET route=probe path=/metrics status=401`) {
		t.Errorf("a refused scrape was not logged:\n%s", got)
	}
}

// The lines of one request, its own and its access line, carry the same
// ids, in both formats.
func TestTheLinesOfOneRequestShareItsIDs(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			in, h, logs := logged(t, format, server.Config{AccessLog: true})
			rec := call(h, http.MethodPost, "/api/v1/tokens", in.Admin, `{"name":"shared","role":"read"}`, nil)
			if rec.Code != http.StatusCreated {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			id := rec.Header().Get("X-Request-Id")
			lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
			if len(lines) != 2 || !strings.Contains(lines[0], "token created") || !strings.Contains(lines[1], "request") {
				t.Fatalf("want the request's own line, then its access line:\n%s", logs.String())
			}
			t.Logf("the lines of one request, as %s:\n%s", format, logs.String())
			ids := regexp.MustCompile(`"?(request_id|trace_id|span_id)"?[=:]"?([0-9a-f]+)`)
			first, second := ids.FindAllStringSubmatch(lines[0], -1), ids.FindAllStringSubmatch(lines[1], -1)
			if len(first) != 3 || fmt.Sprint(first) != fmt.Sprint(second) {
				t.Fatalf("the two lines have different ids:\n%v\n%v", first, second)
			}
			if first[0][2] != id {
				t.Fatalf("request_id %s, but the answer named %s", first[0][2], id)
			}
		})
	}
}

// The pull-through fetches a download starts log with the request's
// request_id and trace_id, though they run on the server's lifetime; a
// sync asked for by a request logs with its ids too.
func TestWorkARequestStartsLogsWithItsIDs(t *testing.T) {
	t.Parallel()
	_, hubURL, _ := upstreamHub(t, server.Config{AnonymousRead: true}, nil)
	in, h, logs := logged(t, "json", server.Config{AnonymousRead: true, Upstream: hubURL, PullThrough: true, PullThroughNoStream: true})
	rec := call(h, http.MethodGet, "/acme/tiny/resolve/main/config.json", "", "", http.Header{"X-Request-Id": {"pull-1"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if rec := call(h, http.MethodPost, "/api/v1/repos/acme/tiny/follow", in.Write, `{}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("follow: %d: %s", rec.Code, rec.Body.String())
	}
	if rec := call(h, http.MethodPost, "/api/v1/repos/acme/tiny/sync", in.Write, "", http.Header{"X-Request-Id": {"sync-1"}}); rec.Code != http.StatusOK {
		t.Fatalf("sync: %d: %s", rec.Code, rec.Body.String())
	}
	want := map[string]string{
		"pull-through recorded a revision; its files are fetched on demand": "pull-1",
		"pull-through fetched a file":                                       "pull-1",
		"followed repository checked":                                       "sync-1",
	}
	for _, line := range jsonLines(t, logs.String()) {
		msg, _ := line["msg"].(string)
		id, ok := want[msg]
		if !ok {
			continue
		}
		delete(want, msg)
		if line["request_id"] != id || line["trace_id"] == nil {
			t.Errorf("%q has request_id %v and trace_id %v, want %s and one", msg, line["request_id"], line["trace_id"], id)
		}
		if line["span_id"] != nil {
			t.Errorf("%q has the request's span_id; the work is not the request", msg)
		}
	}
	for msg := range want {
		t.Errorf("no line %q:\n%s", msg, logs.String())
	}
}
