// SPDX-License-Identifier: MIT

// Package gateway is the enforcement internal/security's Boundary report says
// is missing: a LocalOnly head today is "a claim about the program itself
// rather than something Hydra verifies." This is that verification, a local
// forward proxy that denies anything outside loopback and the addresses the
// user names in config.
//
// Loopback is the default because a private range is not the same as this
// machine: 10/8 or 169.254/16 also reach other hosts on the LAN, a VPN, or a
// cloud metadata service. A model server on another machine is allowed only
// when config lists its address or range, and the metadata addresses are
// refused even then. It governs a head that honours HTTP_PROXY/HTTPS_PROXY,
// which every mainstream CLI/SDK does; a process that opens raw sockets and
// ignores the proxy environment is outside what this can see, same boundary
// internal/security already states for an opaque head in general.
//
// The gate never resolves a name. A DNS query carries the name to a server
// outside the machine whether or not the request is then refused, so
// resolving first would let a head leak data in the names it asks for.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// readHeaderTimeout cuts off a client that never finishes its request headers,
// which would otherwise hold a connection and a goroutine open (gosec G112).
var readHeaderTimeout = 10 * time.Second

// errDenied is the one reason the gate refuses a destination.
var errDenied = errors.New("destination is not loopback or an allowed address")

// metadata are cloud instance metadata addresses. They hand out credentials
// to anything that asks, so no config entry can allow them.
var metadata = []netip.Addr{
	netip.MustParseAddr("169.254.169.254"), // AWS, GCP, Azure, OCI and others
	netip.MustParseAddr("169.254.170.2"),   // AWS ECS task credentials
	netip.MustParseAddr("fd00:ec2::254"),   // AWS over IPv6
}

// ParseAllow turns config's local_hosts into prefixes. A bad entry is an
// error, not a skip: a typo that silently changed the gate would go unnoticed.
func ParseAllow(hosts []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(hosts))
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if p, err := netip.ParsePrefix(h); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(h)
		if err != nil || a.Zone() != "" {
			return nil, fmt.Errorf("egress.local_hosts: %q is not an IP address or CIDR range", h)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// Gateway is a loopback-bound forward proxy: everything through it is
// classified before a byte reaches the target.
type Gateway struct {
	l     net.Listener
	srv   *http.Server
	allow []netip.Prefix
	tr    *http.Transport

	mu      sync.Mutex
	tunnels map[net.Conn]struct{}
}

// Start binds an ephemeral loopback port and begins serving. The caller
// points a subprocess's HTTP_PROXY/HTTPS_PROXY at Addr() and calls Close when
// the subprocess exits; Close also fires on ctx cancellation, so a caller
// that forgets, or exits through a path that skips it, does not leak the
// listener or a live tunnel past its own context's lifetime. allow lists the
// non-loopback addresses the head may reach.
func Start(ctx context.Context, allow []netip.Prefix) (*Gateway, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	g := &Gateway{l: l, allow: allow, tunnels: make(map[net.Conn]struct{})}
	g.tr = newTransport(allow)
	g.srv = &http.Server{Handler: http.HandlerFunc(g.serve), ReadHeaderTimeout: readHeaderTimeout}
	go g.srv.Serve(l)
	go func() {
		<-ctx.Done()
		g.Close()
	}()
	return g, nil
}

// Addr is the proxy's own loopback host:port, suitable for
// "http://"+Addr() as HTTP_PROXY/HTTPS_PROXY.
func (g *Gateway) Addr() string { return g.l.Addr().String() }

// Close stops accepting and shuts the server down, force-closing any CONNECT
// tunnel still relaying.
//
// Shutdown alone does not wait for, or close, a hijacked connection (net/http's
// own documented limit); left alone a target that never closes its side of a
// tunnel leaks the relay goroutines for as long as the process runs. Gateway
// tracks each tunnel's connections itself and closes them here so Close is a
// real "stop", not merely "stop accepting new work."
func (g *Gateway) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := g.srv.Shutdown(ctx)
	g.tr.CloseIdleConnections()

	g.mu.Lock()
	for c := range g.tunnels {
		c.Close()
	}
	g.mu.Unlock()

	return err
}

func (g *Gateway) track(c net.Conn)   { g.mu.Lock(); g.tunnels[c] = struct{}{}; g.mu.Unlock() }
func (g *Gateway) untrack(c net.Conn) { g.mu.Lock(); delete(g.tunnels, c); g.mu.Unlock() }

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request) {
	hostport := r.Host
	if r.Method != http.MethodConnect && r.URL.Host != "" {
		hostport = r.URL.Host
	}

	targets, err := dialTargets(hostport, g.allow)
	if err != nil {
		http.Error(w, "forbidden: "+errDenied.Error(), http.StatusForbidden)
		return
	}

	if r.Method == http.MethodConnect {
		g.tunnel(w, r, targets)
		return
	}
	g.forward(w, r)
}

// tunnel serves a CONNECT: dial one of the literal addresses dialTargets
// returned, hijack the client connection, then relay bytes in both
// directions until either side closes.
func (g *Gateway) tunnel(w http.ResponseWriter, r *http.Request, targets []string) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	target, err := dialFirst(r.Context(), targets)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	client, _, err := hijacker.Hijack()
	if err != nil {
		target.Close()
		return
	}
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		client.Close()
		target.Close()
		return
	}
	g.relay(client, target)
}

// relay pipes both directions and returns once both have finished, so the
// caller never returns while a copy goroutine is still running against a
// connection it is about to leave open with nothing left to read it.
func (g *Gateway) relay(a, b net.Conn) {
	g.track(a)
	g.track(b)
	defer g.untrack(a)
	defer g.untrack(b)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); io.Copy(b, a); halfClose(b) }()
	go func() { defer wg.Done(); io.Copy(a, b); halfClose(a) }()
	wg.Wait()
	a.Close()
	b.Close()
}

// halfClose signals "no more data from me" without tearing down the other
// direction, which may still be relaying. Falls back to a full close on a
// connection type that offers no half-close.
func halfClose(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
		return
	}
	c.Close()
}

// newTransport never consults the process's own HTTP_PROXY/HTTPS_PROXY:
// http.DefaultTransport does, and Hydra itself may be running behind a
// corporate proxy, which would otherwise re-route a request this gateway
// already classified as safe to dial directly. Its dialer goes through
// dialTargets too, so the transport never resolves a name either.
func newTransport(allow []netip.Prefix) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			targets, err := dialTargets(addr, allow)
			if err != nil {
				return nil, err
			}
			return dialFirst(ctx, targets)
		},
	}
}

// forward serves a plain (non-CONNECT) proxied request through g.tr, which
// dials only the literal addresses dialTargets allows.
func (g *Gateway) forward(w http.ResponseWriter, r *http.Request) {
	outReq := r.Clone(r.Context())
	outReq.RequestURI = "" // set on every server Request; RoundTrip rejects it on a client one
	removeHopByHop(outReq.Header)

	resp, err := g.tr.RoundTrip(outReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	removeHopByHop(resp.Header)
	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

var hopByHopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Transfer-Encoding",
	"TE", "Trailer", "Upgrade", "Proxy-Authenticate", "Proxy-Authorization",
}

func removeHopByHop(h http.Header) {
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}

// Allowed reports whether hostport (host, or host:port) is a destination
// the gate lets through: a loopback IP literal, a localhost name, or an IP
// literal inside allow that is not a metadata address. It never consults DNS.
func Allowed(hostport string, allow []netip.Prefix) bool {
	_, err := dialTargets(hostport, allow)
	return err == nil
}

// dialTargets classifies hostport from its literal text and returns the
// addresses to dial, in order. Any name other than localhost is refused
// without a lookup, so the answer can never differ between check and dial.
func dialTargets(hostport string, allow []netip.Prefix) ([]string, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host, port = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]"), ""
	}

	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if !ipAllowed(ip, allow) {
			return nil, errDenied
		}
		return []string{joinHostPort(ip.String(), port)}, nil
	}

	if isLocalhost(host) {
		// RFC 6761 6.3: localhost names are loopback by definition. Both
		// families, since a local server may listen on only one of them.
		return []string{joinHostPort("127.0.0.1", port), joinHostPort("::1", port)}, nil
	}
	return nil, errDenied
}

func ipAllowed(ip netip.Addr, allow []netip.Prefix) bool {
	bare := ip.WithZone("")
	for _, m := range metadata {
		if bare == m {
			return false
		}
	}
	if ip.IsLoopback() {
		return true
	}
	for _, p := range allow {
		if p.Contains(bare) {
			return true
		}
	}
	return false
}

// isLocalhost matches "localhost" and "*.localhost", with or without a
// trailing dot.
func isLocalhost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

// dialFirst returns a connection to the first address that accepts one.
func dialFirst(ctx context.Context, addrs []string) (net.Conn, error) {
	var d net.Dialer
	err := errDenied
	for _, a := range addrs {
		var c net.Conn
		if c, err = d.DialContext(ctx, "tcp", a); err == nil {
			return c, nil
		}
	}
	return nil, err
}

func joinHostPort(host, port string) string {
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}
