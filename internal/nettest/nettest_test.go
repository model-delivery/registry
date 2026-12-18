// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package nettest_test

import (
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/model-delivery/registry/internal/nettest"
)

// The address answers nothing, and its port stays taken, so no other
// server can be given it while the test runs.
func TestGoneURLAnswersNothingAndKeepsItsPort(t *testing.T) {
	t.Parallel()
	url := nettest.GoneURL(t)
	for range 3 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("%s answered %d", url, resp.StatusCode)
		}
	}
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", strings.TrimPrefix(url, "http://"))
	if err == nil {
		_ = ln.Close()
		t.Fatal("the port was free for another server to take")
	}
}
