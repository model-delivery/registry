// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Where the upstream may send the registry.
//
// The operator names each upstream's address and trusts it: it may well be
// on a private network, or on this machine. What an upstream then answers
// is not trusted the same way. A redirect can name any address, and without a
// check a hub that is compromised, or impersonated on an intercepted
// connection, could make the registry fetch from a service that only the
// registry's own network can reach.
//
// So a request that leaves the scheme, host and port of the upstream it
// was made for (another configured upstream's included):
//
//   - never carries the upstream token (Upstream.get), and
//   - is refused if it leads to a loopback, private, link-local,
//     unspecified, shared or reserved address (isLocal).
//
// The second rule is applied twice. A host written as an IP literal is
// refused before anything is sent, and so is a host that is not plain ASCII.
// Every connection made for such a request is then checked when it is made,
// against the address it is actually made to, so a name that resolves to a
// private address is caught and a second lookup cannot give a different
// answer than the one that was checked. Which connections are checked does
// not depend on how the host was written: these requests go through a
// transport of their own, whose every connection is checked.

// sameOrigin reports whether b is the same scheme, host and port as a.
func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(dialAddr(a), dialAddr(b))
}

// dialAddr is the host:port a connection for u is made to.
func dialAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// isLocal reports whether a is an address that only this machine or its
// own network can reach, or one that no public host has.
//
// net/netip names loopback (127.0.0.0/8, ::1), private (10.0.0.0/8,
// 172.16.0.0/12, 192.168.0.0/16, fc00::/7), link-local (169.254.0.0/16,
// fe80::/10, and the multicast ones) and unspecified addresses. The ranges
// it does not name are in localRanges, and an address that carries an IPv4
// address for a translator to reach is judged by that address
// (embeddedIPv4).
func isLocal(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	if a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() || a.IsUnspecified() || a.IsMulticast() {
		return true
	}
	for _, r := range localRanges {
		if r.prefix.Contains(a) {
			return true
		}
	}
	for _, r := range embeddedIPv4 {
		if r.prefix.Contains(a) {
			b := a.As16()
			return isLocal(netip.AddrFrom4([4]byte(b[r.at : r.at+4])))
		}
	}
	return false
}

// localRanges are refused whole, beside what net/netip names. Multicast
// (224.0.0.0/4, ff00::/8) is refused through IsMulticast.
var localRanges = []struct {
	prefix netip.Prefix
	why    string
}{
	{netip.MustParsePrefix("0.0.0.0/8"), "this network; some systems connect it to this machine"},
	{netip.MustParsePrefix("100.64.0.0/10"), "shared address space: carrier-grade NAT, overlay networks, some cloud metadata services"},
	{netip.MustParsePrefix("192.0.0.0/24"), "IETF protocol assignments, not for public hosts"},
	{netip.MustParsePrefix("198.18.0.0/15"), "benchmarking networks, used inside some networks"},
	{netip.MustParsePrefix("240.0.0.0/4"), "reserved, and the broadcast address"},
	{netip.MustParsePrefix("::/96"), "IPv4-compatible IPv6 (::a.b.c.d), deprecated and not routed"},
	{netip.MustParsePrefix("64:ff9b:1::/48"), "NAT64 for local use; where the IPv4 address sits in it is up to the network"},
	{netip.MustParsePrefix("fec0::/10"), "site-local, deprecated but still honoured by some networks"},
}

// embeddedIPv4 are ranges whose addresses stand for an IPv4 address, which
// a translator or relay then reaches. The four bytes from at are that
// address, and it is what is judged.
var embeddedIPv4 = []struct {
	prefix netip.Prefix
	at     int
	why    string
}{
	{netip.MustParsePrefix("64:ff9b::/96"), 12, "NAT64, well-known prefix: the last 32 bits"},
	{netip.MustParsePrefix("2002::/16"), 2, "6to4: the 32 bits after the prefix"},
}

// hopKey marks a request's context as a hop away from the upstream it was
// made for. Its value is a *hop.
type hopKey struct{}

// hop is what the transport learns about one guarded request.
type hop struct {
	// viaProxy is set when the request goes through the operator's proxy,
	// so the one connection made for it is to the proxy.
	viaProxy atomic.Bool
}

// guardHop prepares a request to target, a host other than the configured
// upstream. It refuses a local address written as a literal, and a host
// that is not plain ASCII, and marks the context so that every connection
// made for the request is checked.
func guardHop(ctx context.Context, target *url.URL) (context.Context, error) {
	host := target.Hostname()
	// net/http maps a host that is not ASCII (fullwidth digits, for one) to
	// another name before it connects. A hub's redirect names an ASCII
	// host, so such a host is refused rather than mapped here a second way.
	for i := range len(host) {
		if host[i] >= 0x80 {
			return nil, fmt.Errorf("%w: it redirected to %q, a host name that is not plain ASCII", ErrUnsafeUpstream, target.Host)
		}
	}
	if ip, err := netip.ParseAddr(strings.TrimSuffix(host, ".")); err == nil && isLocal(ip) {
		return nil, fmt.Errorf("%w: it redirected to %s, a local or reserved address", ErrUnsafeUpstream, target.Host)
	}
	return context.WithValue(ctx, hopKey{}, &hop{}), nil
}

// timeouts bounds how long the registry waits on an upstream host before
// any content flows.
type timeouts struct {
	// dial is the limit on opening a connection.
	dial time.Duration
	// tlsHandshake is the limit on the TLS handshake that follows.
	tlsHandshake time.Duration
	// responseHeader is how long a host may take to start answering once the
	// request has been sent.
	responseHeader time.Duration
}

// upstreamTimeouts is what the default client waits. There is deliberately
// no limit on a whole request: a model file takes as long as it takes, and a
// transfer that is moving is never cut. What is bounded is a host that
// accepts a connection and then says nothing, which would otherwise hold a
// pull-through job until the job's own timeout, hours later.
var upstreamTimeouts = timeouts{
	dial:           30 * time.Second,
	tlsHandshake:   15 * time.Second,
	responseHeader: time.Minute,
}

// keepAlive is how often an idle upstream connection is probed.
const keepAlive = 30 * time.Second

// guardedClient is the HTTP client used unless Upstream.Client overrides it.
// It has no Timeout of its own, for the reason given at upstreamTimeouts.
var guardedClient = &http.Client{Transport: guardedTransport(upstreamTimeouts)}

// guarded sends a request to a configured upstream through one transport,
// and a request marked by guardHop through another, whose connections are
// all checked. The two keep separate pools of idle connections, so a hop
// never reuses a connection that was opened without the check.
type guarded struct {
	open, hops *http.Transport
}

// guardedTransport is the default transport with two changes: every
// connection made for a guarded hop is refused if it is to a local address,
// and connecting, the TLS handshake and the wait for an answer to begin are
// each limited by limits.
//
// When a proxy is configured, a hop's connection is to the proxy, not to the
// hop's host, and it is not checked: the proxy is the operator's own and
// resolves the name itself, so what it may reach is its policy. A host
// written as a local IP literal is still refused before anything is sent.
func guardedTransport(limits timeouts) *guarded {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	return newGuarded(limits, base, isLocal)
}

// newGuarded builds the transports from base, with its proxy, and refuses a
// hop's connection to an address that local reports.
func newGuarded(limits timeouts, base *http.Transport, local func(netip.Addr) bool) *guarded {
	open := base.Clone()
	open.TLSHandshakeTimeout = limits.tlsHandshake
	open.ResponseHeaderTimeout = limits.responseHeader
	open.DialContext = (&net.Dialer{Timeout: limits.dial, KeepAlive: keepAlive}).DialContext

	hops := open.Clone()
	proxy := base.Proxy
	hops.Proxy = func(r *http.Request) (*url.URL, error) {
		if proxy == nil {
			return nil, nil
		}
		p, err := proxy(r)
		if h, _ := r.Context().Value(hopKey{}).(*hop); h != nil && p != nil {
			h.viaProxy.Store(true)
		}
		return p, err
	}
	toProxy := &net.Dialer{Timeout: limits.dial, KeepAlive: keepAlive}
	checked := &net.Dialer{Timeout: limits.dial, KeepAlive: keepAlive, Control: refuseLocal(local)}
	hops.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if h, _ := ctx.Value(hopKey{}).(*hop); h != nil && h.viaProxy.Load() {
			return toProxy.DialContext(ctx, network, addr)
		}
		return checked.DialContext(ctx, network, addr)
	}
	return &guarded{open: open, hops: hops}
}

// RoundTrip sends r through the transport its context asks for.
func (g *guarded) RoundTrip(r *http.Request) (*http.Response, error) {
	if _, ok := r.Context().Value(hopKey{}).(*hop); ok {
		return g.hops.RoundTrip(r)
	}
	return g.open.RoundTrip(r)
}

// CloseIdleConnections closes the idle connections of both transports.
func (g *guarded) CloseIdleConnections() {
	g.open.CloseIdleConnections()
	g.hops.CloseIdleConnections()
}

// refuseLocal returns a net.Dialer Control hook. It runs after the name has
// been resolved and before the connection is attempted, with the address
// that will actually be connected to.
func refuseLocal(local func(netip.Addr) bool) func(string, string, syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("%w: cannot tell where %q leads", ErrUnsafeUpstream, address)
		}
		if local(ap.Addr()) {
			return fmt.Errorf("%w: it redirected to a host at %s, a local or reserved address", ErrUnsafeUpstream, ap.Addr())
		}
		return nil
	}
}
