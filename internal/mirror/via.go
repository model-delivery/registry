// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"context"
	"net/http"
	"strings"
)

// Registries can be each other's upstream, so a question one of them
// cannot answer may come back to it: B asks A, and A, which does not hold
// the revision either, asks B. Without a way to tell, B's second request
// would wait for the very fetch that is waiting for A.
//
// Every request a registry sends to an upstream therefore names the
// registries the question has passed through, in ViaHeader, ending with
// itself. A registry that finds itself in the header of a request answers
// it from what it holds and asks no upstream (the server's part), so the
// asker goes on to its next upstream. A hub that is not a registry ignores
// the header.

// ViaHeader lists the registries a request to an upstream has passed
// through, oldest first, separated by commas. Each is named by an id it
// made up when it started.
const ViaHeader = "X-Registry-Via"

const (
	// MaxVia is the longest chain that is passed on. A request that arrives
	// with one this long is treated as one that has come back (ParseVia).
	MaxVia = 16
	// maxViaID is the longest id accepted in a chain.
	maxViaID = 64
)

type viaKey struct{}

// WithVia returns ctx carrying chain, the registries the request being
// served has already passed through. Upstream requests made with it pass
// the chain on.
func WithVia(ctx context.Context, chain []string) context.Context {
	if len(chain) == 0 {
		return ctx
	}
	return context.WithValue(ctx, viaKey{}, chain)
}

// Via is the chain ctx carries; nil when it carries none.
func Via(ctx context.Context) []string {
	chain, _ := ctx.Value(viaKey{}).([]string)
	return chain
}

// ParseVia reads the chain from a request's headers. The header is the
// caller's to write, so a chain is taken only if every id in it is 1 to 64
// letters, digits, '-' or '_'; anything else is no chain at all. full
// reports a chain of MaxVia ids or more, which is cut to MaxVia: nothing
// that long is a chain of registries someone set up on purpose.
func ParseVia(h http.Header) (chain []string, full bool) {
	for _, v := range h.Values(ViaHeader) {
		for id := range strings.SplitSeq(v, ",") {
			id = strings.TrimSpace(id)
			if !viaIDOK(id) {
				return nil, false
			}
			if len(chain) == MaxVia {
				return chain, true
			}
			chain = append(chain, id)
		}
	}
	return chain, len(chain) == MaxVia
}

func viaIDOK(id string) bool {
	if id == "" || len(id) > maxViaID {
		return false
	}
	for i := range len(id) {
		switch c := id[i]; {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// viaFor is the value of ViaHeader for a request this registry, named
// instance, sends while serving a request that arrived with ctx's chain.
// It is empty when there is nothing to say.
func viaFor(ctx context.Context, instance string) string {
	chain := Via(ctx)
	if instance == "" {
		return strings.Join(chain, ",")
	}
	return strings.Join(append(chain[:len(chain):len(chain)], instance), ",")
}
