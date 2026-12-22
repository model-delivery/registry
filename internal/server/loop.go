// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/model-delivery/registry/internal/mirror"
)

// Registries can list each other as upstreams, so what one of them asks an
// upstream can come back to it as a request (mirror's via.go). Such a
// request is answered from what the registry holds and starts no
// pull-through, for a listing or for a file: the fetch it would start, or
// join, is the one whose question it is. The asker then goes on to its
// next upstream.
//
// A request that has passed through another registry also never joins a job
// that another request started, and none joins its (jobKey). When both of
// two registries are asked for one model at the same moment, each has a job
// waiting for the other's answer; the other's question must not wait for
// that job in turn. It costs a second fetch of the same file when the two
// coincide.
//
// The header is the caller's to write, and what it gets is for that request
// alone: a chain that names this registry, or is so long that the next
// registry takes it for one that has come back, can make the answer "not
// found", which is neither shared with other requests nor remembered.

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

// jobKey is the key a pull-through job for a request is shared under: key,
// and the chain the request arrived with, if any.
func jobKey(ctx context.Context, key string) string {
	if chain := mirror.Via(ctx); len(chain) > 0 {
		return key + " via " + strings.Join(chain, ",")
	}
	return key
}

// cameBack reports whether the request whose context ctx is has already
// passed through this registry.
func cameBack(ctx context.Context) bool {
	back, _ := ctx.Value(cameBackKey{}).(bool)
	return back
}
