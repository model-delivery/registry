// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"context"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestParseVia(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a,", MaxVia+3) + "a"
	tests := []struct {
		name     string
		values   []string
		want     []string
		wantFull bool
	}{
		{name: "no header"},
		{name: "one registry", values: []string{"1f2e3d"}, want: []string{"1f2e3d"}},
		{name: "several, with spaces", values: []string{"a1, b2 ,c3"}, want: []string{"a1", "b2", "c3"}},
		{name: "the header sent twice", values: []string{"a1", "b2"}, want: []string{"a1", "b2"}},
		{name: "an empty id is no chain", values: []string{"a1,,b2"}},
		{name: "an id with other characters is no chain", values: []string{"a1,b 2"}},
		{name: "an id too long is no chain", values: []string{strings.Repeat("a", maxViaID+1)}},
		{name: "the longest id", values: []string{strings.Repeat("a", maxViaID)}, want: []string{strings.Repeat("a", maxViaID)}},
		{name: "a chain past the limit is cut and full", values: []string{long}, want: slices.Repeat([]string{"a"}, MaxVia), wantFull: true},
		{name: "a chain at the limit is full", values: []string{strings.TrimSuffix(strings.Repeat("a,", MaxVia), ",")}, want: slices.Repeat([]string{"a"}, MaxVia), wantFull: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := http.Header{}
			for _, v := range tt.values {
				h.Add(ViaHeader, v)
			}
			got, full := ParseVia(h)
			if !slices.Equal(got, tt.want) || full != tt.wantFull {
				t.Fatalf("ParseVia = %q, full %v; want %q, full %v", got, full, tt.want, tt.wantFull)
			}
		})
	}
}

// An upstream is told the chain the request arrived with and then this
// registry; a host the upstream redirects to is told nothing.
func TestUpstreamRequestsNameTheRegistriesPassedThrough(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		arrived  []string
		instance string
		want     string
	}{
		{name: "the registry's own request", instance: "me", want: "me"},
		{name: "on behalf of a request that passed through others", arrived: []string{"a", "b"}, instance: "me", want: "a,b,me"},
		{name: "no name of its own", arrived: []string{"a"}, want: "a"},
		{name: "nothing to say"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			arrived := slices.Clone(tt.arrived)
			ctx := WithVia(context.Background(), arrived)
			if got := viaFor(ctx, tt.instance); got != tt.want {
				t.Fatalf("viaFor = %q, want %q", got, tt.want)
			}
			// The chain in the context is shared by every request made with
			// it, so it is never appended to in place.
			if !slices.Equal(Via(ctx), tt.arrived) {
				t.Fatalf("the context's chain became %q", Via(ctx))
			}
		})
	}
}

// The chain goes to the upstream and stops there: a host the upstream
// redirects to is not told which registries are asking.
func TestViaIsSentToTheUpstreamAndNotToWhereItRedirects(t *testing.T) {
	t.Parallel()
	other := newElsewhere(t, "a public page")
	h := redirectingHub(t, func() string { return "http://localhost:" + other.port(t) + "/public" })
	redirect := h.wrap
	var mu sync.Mutex
	var seen []string
	h.wrap = func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		seen = append(seen, r.Header.Get(ViaHeader))
		mu.Unlock()
		return redirect(w, r)
	}
	// Here a loopback address stands in for a public one.
	public := func(netip.Addr) bool { return false }
	up := &Upstream{Endpoint: h.URL, Instance: "me", Client: &http.Client{Transport: newGuarded(upstreamTimeouts, &http.Transport{}, public)}}
	resp, err := up.get(WithVia(context.Background(), []string{"first"}), h.URL+filePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seen, []string{"first,me"}) {
		t.Fatalf("the upstream saw %q, want the chain and this registry", seen)
	}
	if reqs := other.requests(); len(reqs) != 1 || reqs[0].Header.Get(ViaHeader) != "" {
		t.Fatalf("the other host saw %d requests, the first with %s %q", len(reqs), ViaHeader, reqs[0].Header.Get(ViaHeader))
	}
}
