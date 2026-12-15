// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"os"
	"testing"

	"github.com/model-delivery/registry/internal/regtest"
)

// TestMain keeps one test's server from breaking another test's request;
// see regtest.KeepIdleConnections.
func TestMain(m *testing.M) {
	regtest.KeepIdleConnections()
	os.Exit(m.Run())
}
