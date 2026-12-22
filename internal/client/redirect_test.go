// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// sink records what reaches the address a registry redirects to.
type sink struct {
	*httptest.Server
	mu    sync.Mutex
	auths []string
	body  string
}

func newSink(t *testing.T, status int) *sink {
	t.Helper()
	s := &sink{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.auths, s.body = append(s.auths, r.Header.Get("Authorization")), s.body+string(raw)
		s.mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"name":"x"}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func redirecting(t *testing.T, status int, to func(r *http.Request) string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, to(r), status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// The sink is the same host on another port, where Go's own client would
// send the token.
func TestTheTokenDoesNotFollowARedirectToAnotherAddress(t *testing.T) {
	t.Parallel()
	store := newSink(t, http.StatusOK)
	c := New(redirecting(t, http.StatusFound, func(*http.Request) string { return store.URL + "/object" }), "SECRET")
	if _, err := c.Whoami(context.Background()); err != nil {
		t.Fatalf("a download sent on to another address: %v", err)
	}
	if len(store.auths) != 1 || store.auths[0] != "" {
		t.Fatalf("the other address was sent %q, want one request and no token", store.auths)
	}

	refusing := newSink(t, http.StatusUnauthorized)
	c = New(redirecting(t, http.StatusFound, func(*http.Request) string { return refusing.URL }), "SECRET")
	if _, err := c.Whoami(context.Background()); !errors.Is(err, ErrTokenWithheld) || !strings.Contains(err.Error(), refusing.URL) {
		t.Fatalf("a refusal there: %v, want it to name the address", err)
	}
}

func TestARequestBodyDoesNotFollowARedirectToAnotherAddress(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		other := newSink(t, http.StatusOK)
		c := New(redirecting(t, status, func(*http.Request) string { return other.URL }), "SECRET")
		_, err := c.Mirror(context.Background(), "acme/x", "main", "hf_UPSTREAM", nil)
		if !errors.Is(err, errRedirectedAway) || len(other.auths) != 0 {
			t.Errorf("%d: %v; the other address had %d requests and %q", status, err, len(other.auths), other.body)
		}
	}
}

func TestTheTokenFollowsARedirectWithinTheRegistry(t *testing.T) {
	t.Parallel()
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/moved" {
			http.Redirect(w, r, "/moved", http.StatusFound)
			return
		}
		auth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"name":"x"}`)
	}))
	t.Cleanup(srv.Close)
	if _, err := New(srv.URL, "SECRET").Whoami(context.Background()); err != nil || auth != "Bearer SECRET" {
		t.Fatalf("%v, Authorization %q", err, auth)
	}
}

func TestStaysWith(t *testing.T) {
	t.Parallel()
	tests := []struct {
		from, to string
		want     bool
	}{
		{"https://a.example/x", "https://A.example:443/y", true},
		{"http://a.example", "https://a.example", true},
		{"https://a.example", "http://a.example", false},
		{"https://a.example", "https://a.example:9000", false},
		{"http://a.example:8080", "https://a.example", false},
		{"https://a.example", "https://s3.a.example", false},
		{"https://a.example", "https://b.example", false},
	}
	for _, tc := range tests {
		from, err := url.Parse(tc.from)
		if err != nil {
			t.Fatal(err)
		}
		to, err := url.Parse(tc.to)
		if err != nil {
			t.Fatal(err)
		}
		if got := staysWith(from, to); got != tc.want {
			t.Errorf("staysWith(%s, %s) = %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
}
