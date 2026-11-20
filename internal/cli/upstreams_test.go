// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/model-delivery/registry/internal/client"
	"github.com/model-delivery/registry/internal/mirror"
	"github.com/model-delivery/registry/internal/regtest"
	"github.com/model-delivery/registry/internal/server"
)

// How --upstream and the upstream tokens are read. One address means what
// it always has; several are tried in order, each with its own token.
func TestUpstreamSettings(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		value   string
		env     map[string]string
		want    []server.UpstreamConfig
		wantErr string // what the usage error mentions
	}{
		{name: "unset is the Hugging Face Hub, with the token as before", value: mirror.DefaultEndpoint,
			env:  map[string]string{"REGISTRY_UPSTREAM_TOKEN": "hf-token"},
			want: []server.UpstreamConfig{{URL: mirror.DefaultEndpoint, Token: "hf-token"}}},
		{name: "empty is the Hugging Face Hub, as before", value: "",
			want: []server.UpstreamConfig{{URL: mirror.DefaultEndpoint}}},
		{name: "one address is used exactly as given", value: "https://hub.example/",
			env:  map[string]string{"REGISTRY_UPSTREAM_TOKEN": "t1"},
			want: []server.UpstreamConfig{{URL: "https://hub.example/", Token: "t1"}}},
		{name: "one address that is not a URL is still taken as given", value: "hub.example",
			want: []server.UpstreamConfig{{URL: "hub.example"}}},
		{name: "several, each with its token", value: "https://a.example, https://b.example,https://c.example",
			env: map[string]string{"REGISTRY_UPSTREAM_TOKEN": "t1", "REGISTRY_UPSTREAM_TOKEN_3": "t3"},
			want: []server.UpstreamConfig{{URL: "https://a.example", Token: "t1"}, {URL: "https://b.example"},
				{URL: "https://c.example", Token: "t3"}}},
		{name: "a token for an upstream that is not configured", value: "https://a.example,https://b.example",
			env: map[string]string{"REGISTRY_UPSTREAM_TOKEN_3": "t3"}, wantErr: "REGISTRY_UPSTREAM_TOKEN_3 is set"},
		{name: "a numbered token with one upstream", value: "https://a.example",
			env: map[string]string{"REGISTRY_UPSTREAM_TOKEN_2": "t2"}, wantErr: "REGISTRY_UPSTREAM_TOKEN_2 is set"},
		{name: "a token numbered far beyond the list", value: "https://a.example,https://b.example",
			env: map[string]string{"REGISTRY_UPSTREAM_TOKEN_42": "t"}, wantErr: "REGISTRY_UPSTREAM_TOKEN_42 is set"},
		{name: "a second name for the first token", value: "https://a.example,https://b.example",
			env: map[string]string{"REGISTRY_UPSTREAM_TOKEN_1": "t"}, wantErr: "REGISTRY_UPSTREAM_TOKEN_1 is set"},
		{name: "an empty entry", value: "https://a.example,,https://b.example", wantErr: "upstream 2"},
		{name: "a trailing comma", value: "https://a.example,", wantErr: "upstream 2"},
		{name: "one listed twice", value: "https://a.example,https://a.example/", wantErr: "upstream 2 is upstream 1 again"},
		{name: "one that is not a URL among several", value: "https://a.example,b.example", wantErr: "not an http or https URL"},
		{name: "too many", value: strings.Repeat("https://a.example/x,", 8) + "https://b.example", wantErr: "at most 8"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := &env{getenv: func(k string) string { return tc.env[k] }}
			got, err := upstreamSettings(e, tc.value)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %+v, %v; want an error mentioning %q", got, err, tc.wantErr)
				}
				if !errors.As(err, new(usageError)) {
					t.Fatalf("%v is not a usage error", err)
				}
				for _, secret := range tc.env {
					if strings.Contains(err.Error(), secret) && len(secret) > 1 {
						t.Fatalf("the error shows a token: %v", err)
					}
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

// A token that names no configured upstream stops the server before it
// starts.
func TestServeRefusesATokenForAnUnconfiguredUpstream(t *testing.T) {
	t.Parallel()
	code, errOut := serveOnce(t, map[string]string{
		"REGISTRY_ADMIN_TOKEN":      "md_admin_token_for_the_upstreams_test",
		"REGISTRY_UPSTREAM":         "https://a.example,https://b.example",
		"REGISTRY_UPSTREAM_TOKEN_3": "token-for-nobody",
	})
	if code != 2 || !strings.Contains(errOut, "REGISTRY_UPSTREAM_TOKEN_3") {
		t.Fatalf("exit code %d, want 2 with the variable named:\n%s", code, errOut)
	}
	if strings.Contains(errOut, "token-for-nobody") || strings.Contains(errOut, "registry listening") {
		t.Fatalf("the token was shown, or the server started:\n%s", errOut)
	}
}

// The start-up log lists the upstreams in order, without their tokens.
func TestServeLogsTheUpstreamsInOrder(t *testing.T) {
	t.Parallel()
	logs, addr, stop := regtest.RunServe(t, Run, t.TempDir(), map[string]string{
		"REGISTRY_ADMIN_TOKEN":      "md_admin_token_for_the_upstreams_test",
		"REGISTRY_UPSTREAM":         "https://first.example,https://user:password@second.example",
		"REGISTRY_UPSTREAM_TOKEN":   "secret-of-the-first",
		"REGISTRY_UPSTREAM_TOKEN_2": "secret-of-the-second",
	})
	if addr == "" {
		t.Fatalf("serve did not start:\n%s", logs)
	}
	if code := stop(); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	out := logs.String()
	first := strings.Index(out, "position=1 url=https://first.example token=true")
	second := strings.Index(out, "position=2 url=https://user:xxxxx@second.example token=true")
	if first < 0 || second < first {
		t.Fatalf("the upstreams are not listed in order:\n%s", out)
	}
	for _, secret := range []string{"secret-of-the-first", "secret-of-the-second", "password"} {
		if strings.Contains(out, secret) {
			t.Fatalf("the log shows %q:\n%s", secret, out)
		}
	}
}

// modelctl upstreams shows the registry's upstreams in order and how each
// is doing, to an admin.
func TestUpstreamsCommand(t *testing.T) {
	t.Parallel()
	gone := "http://127.0.0.1:1"
	in := regtest.Start(t, server.Config{AnonymousRead: true, Upstreams: []server.UpstreamConfig{
		{URL: gone, Token: "secret-of-the-first"}, {URL: "https://second.example"},
	}})
	f := &fixture{url: in.URL, admin: in.Admin, reg: in.Reg, data: in.Data}

	code, out, errOut := f.run(t, f.admin, "upstreams")
	if code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "1 ") || !strings.Contains(lines[1], gone) || !strings.Contains(lines[1], "yes") ||
		!strings.HasPrefix(lines[2], "2 ") || !strings.Contains(lines[2], "https://second.example") || !strings.Contains(lines[2], "closed") {
		t.Fatalf("output:\n%s", out)
	}
	if strings.Contains(out, "secret-of") {
		t.Fatalf("a token is shown:\n%s", out)
	}

	code, out, _ = f.run(t, f.admin, "upstreams", "--json")
	var doc client.UpstreamList
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || len(doc.Upstreams) != 2 || doc.Upstreams[0].URL != gone {
		t.Fatalf("--json: code %d, %s", code, out)
	}

	// Not for a token without the admin role.
	read, err := in.Reg.CreateToken(context.Background(), "reader", "read")
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := f.run(t, read, "upstreams"); code == 0 || !strings.Contains(errOut, "permission") {
		t.Fatalf("a read token: code %d, %s", code, errOut)
	}
}

// A branch held because a later upstream answered is counted and
// explained, like the other refs that were left as they were.
func TestHeldRefsAreReported(t *testing.T) {
	t.Parallel()
	refs := []client.RefResult{
		{Name: "main", Kind: "branch", Outcome: client.RefHeld, SHA: "b", Previous: "a", Detail: "the branch came from upstream 1"},
		{Name: "v1", Kind: "tag", Outcome: client.RefMirrored, SHA: "c"},
	}
	if got := refCounts(refs); got != "1 mirrored, 1 held" {
		t.Fatalf("refCounts = %q", got)
	}
	var stdout, stderr bytes.Buffer
	c := &command{e: &env{stdout: &stdout, stderr: &stderr}}
	c.printRefs(refs)
	if !strings.Contains(stdout.String(), "held") || !strings.Contains(stderr.String(), "Warning: branch main: the branch came from upstream 1") {
		t.Fatalf("stdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
}
