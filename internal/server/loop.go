// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"net/http"
	"slices"

	"github.com/model-delivery/registry/internal/mirror"
)

// Registries can list each other as upstreams, so what one of them asks an
// upstream can come back to it as a request (mirror's via.go). Such a
// request is answered from what the registry holds and starts no
// pull-through, for a listing or for a file: the fetch it would start, or
// join, is the one whose question it is. The asker then goes on to its
// next upstream.
//
// The header is the caller's to write. All a client gains by naming this
// registry in it is that its own request is not pulled through.

type cameBackKey struct{}

// withVia reads the chain of registries a request has passed through and
// returns ctx carrying it, for the upstream requests made on the request's
// behalf to pass on, and carrying whether the request has come back: this
// registry is in the chain, or the chain is as long as one may get.
func (s *Server) withVia(ctx context.Context, h http.Header) context.Context {
	chain, full := mirror.ParseVia(h)
	if len(chain) == 0 {
		return ctx
	}
	ctx = mirror.WithVia(ctx, chain)
	if full || slices.Contains(chain, s.instance) {
		ctx = context.WithValue(ctx, cameBackKey{}, true)
	}
	return ctx
}

// cameBack reports whether the request whose context ctx is has already
// passed through this registry.
func cameBack(ctx context.Context) bool {
	back, _ := ctx.Value(cameBackKey{}).(bool)
	return back
}
