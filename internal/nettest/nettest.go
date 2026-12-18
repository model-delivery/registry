// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

// Package nettest has what tests need of the network and nothing of the
// registry, so that every package's tests can use it. Test code only.
package nettest

import (
	"net"
	"sync"
	"testing"
)

// GoneURL is the address of a server that cannot be reached, for as long as
// the test runs: every connection to it is dropped before a byte is
// answered.
//
// It keeps its port. The address of a server that was started and closed
// is not safe to use for this: the port is free again, and another test
// running at the same time may be given it, so that the "unreachable"
// address answers, and that other test's server is asked things it does
// not expect.
func GoneURL(t testing.TB) string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // the listener was closed
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return "http://" + ln.Addr().String()
}
