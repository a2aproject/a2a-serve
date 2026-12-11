// Copyright 2026 The A2A Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package egressrules guards the requests the server sends to addresses that
// other parties pick, such as the interfaces on a contact's card and the
// redirects of a webhook.
package egressrules

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrPrivateAddress is the error of a connection from a public origin to a
// private address.
var ErrPrivateAddress = errors.New("a public URL can't lead to a private address")

// ErrInsecureRedirect is the error of a redirect from https to http.
var ErrInsecureRedirect = errors.New("refusing a redirect from https to http")

// ErrResponseTooLarge is the error of reading a response over the limit.
var ErrResponseTooLarge = errors.New("response too large")

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	// Shared address space, where Tailscale puts tailnet addresses.
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	// NAT64 and 6to4 addresses embed an IPv4 address, which may be private.
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
	// IPv4-compatible, IETF protocol, documentation, deprecated site-local
	// and SRv6 addresses.
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("5f00::/16"),
	netip.MustParsePrefix("fec0::/10"),
	// The discard prefix, and IPv4-mapped addresses that a parser didn't
	// unmap.
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("::ffff:0:0/96"),
}

// azureWireServer is the address of the host services of Azure VMs, which
// hand out VM settings, such as those of extensions. Azure routes it
// through the default gateway, so it looks public.
var azureWireServer = netip.AddrFrom4([4]byte{168, 63, 129, 16})

// Special reports whether ip belongs to this host or its link, or to no
// host at all: loopback, unspecified, link-local, as cloud metadata
// services are, multicast or reserved. It also reports the Azure
// WireServer. A rule that allows a name never reaches it.
func Special(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip == azureWireServer || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) ||
		netip.MustParsePrefix("0.0.0.0/8").Contains(ip) || netip.MustParsePrefix("240.0.0.0/4").Contains(ip)
}

// Public reports whether ip is a public unicast address: not loopback,
// private, link-local or on the tailnet.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip == azureWireServer {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// Transport returns a transport for requests that start at origin, a URL
// the owner configured. Once its first connection to the origin reaches a
// public address, it connects to public addresses only, so that a card or
// a redirect can't lead it into a private network. An origin on a private
// network, such as the tailnet or the LAN, may lead anywhere.
//
// It checks the address each connection dials, so a name that resolves
// differently later can't get around it. Connections through a proxy from
// the environment go unchecked, as the proxy picks the address.
func Transport(origin string) *http.Transport {
	return newTransport(origin, func(ap netip.AddrPort) bool { return Public(ap.Addr()) })
}

func newTransport(origin string, public func(netip.AddrPort) bool) *http.Transport {
	return newGuard(originAddr(origin), public).transport()
}

// originAddr is the host and port that origin connects to, or "".
func originAddr(origin string) string {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), defaultPorts[u.Scheme])))
}

func newGuard(origin string, public func(netip.AddrPort) bool) *guard {
	return &guard{origin: origin, public: public, proxies: map[string]bool{}, onPublic: func() {}}
}

func (g *guard) transport() *http.Transport {
	return &http.Transport{
		Proxy:                 g.proxy,
		DialContext:           g.dial,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

var defaultPorts = map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080"}

// guard decides which addresses the connections of one transport may reach.
type guard struct {
	// origin is the host and port of the origin.
	origin string
	public func(netip.AddrPort) bool

	mu sync.Mutex
	// decided is set by the first connection to the origin; until then
	// the origin counts as public.
	decided bool
	// open is set when the origin is on a private network.
	open    bool
	proxies map[string]bool
	// onPublic is called once the first connection finds the origin public.
	onPublic func()
}

func (g *guard) proxy(r *http.Request) (*url.URL, error) {
	u, err := http.ProxyFromEnvironment(r)
	if u == nil || err != nil {
		return u, err
	}
	g.mu.Lock()
	g.proxies[net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), defaultPorts[u.Scheme], "80"))] = true
	g.mu.Unlock()
	return u, nil
}

func (g *guard) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	viaProxy := g.proxies[addr]
	first := !g.decided && strings.EqualFold(addr, g.origin)
	g.mu.Unlock()
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if !viaProxy && !first {
		d.Control = func(_, address string, _ syscall.RawConn) error { return g.check(host, address) }
	}
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil || !first {
		return conn, err
	}
	// The address the first connection to the origin reached decides, so
	// that a name with a closed private address next to its public one
	// can't open the guard.
	if err := g.decide(host, conn.RemoteAddr().String()); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return conn, nil
}

func (g *guard) decide(host, address string) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	g.mu.Lock()
	foundPublic := false
	if !g.decided {
		g.decided, g.open = true, !g.public(ap)
		foundPublic = !g.open
	}
	g.mu.Unlock()
	if foundPublic {
		g.onPublic()
	}
	return g.check(host, address)
}

func (g *guard) check(host, address string) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	g.mu.Lock()
	open := g.open
	g.mu.Unlock()
	if open || g.public(ap) {
		return nil
	}
	return fmt.Errorf("%w: %s is at %s", ErrPrivateAddress, host, ap.Addr())
}

// Transports keeps the transport of each origin, so that connections are
// reused and an origin found public stays public for the life of the
// process: a name that resolves to a private address later can't open the
// guard of a new transport. It keeps at most max transports and closes the
// least recently used one beyond, and remembers up to [maxPublicOrigins]
// public origins.
type Transports struct {
	public func(netip.AddrPort) bool
	max    int

	mu      sync.Mutex
	entries map[string]*transportEntry
	// tick orders the entries and public origins by their last use.
	tick uint64
	// publicOrigins are the origins found public, with the tick they were
	// last used at.
	publicOrigins map[string]uint64
}

type transportEntry struct {
	tr   *http.Transport
	used uint64
}

// maxPublicOrigins bounds the public origins a [Transports] remembers.
const maxPublicOrigins = 4096

// NewTransports returns the transports of up to max origins at once.
func NewTransports(max int) *Transports {
	return newTransports(max, func(ap netip.AddrPort) bool { return Public(ap.Addr()) })
}

func newTransports(max int, public func(netip.AddrPort) bool) *Transports {
	return &Transports{public: public, max: max, entries: map[string]*transportEntry{}, publicOrigins: map[string]uint64{}}
}

// Get returns the transport for requests that start at origin, as
// [Transport] does, shared with earlier requests to the same host and port.
func (t *Transports) Get(origin string) *http.Transport {
	key := originAddr(origin)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.tick++
	if e := t.entries[key]; e != nil {
		e.used = t.tick
		return e.tr
	}
	g := newGuard(key, t.public)
	if _, ok := t.publicOrigins[key]; ok {
		// An earlier transport found the origin public.
		g.decided = true
		t.publicOrigins[key] = t.tick
	} else {
		g.onPublic = func() { t.rememberPublic(key) }
	}
	e := &transportEntry{tr: g.transport(), used: t.tick}
	t.entries[key] = e
	for len(t.entries) > max(t.max, 1) {
		t.evictLocked()
	}
	return e.tr
}

// Forget drops the transport of origin and whether it was found public, so
// that the next connection decides again. Call it only for a change the
// owner made, such as adding a contact again.
func (t *Transports) Forget(origin string) {
	key := originAddr(origin)
	t.mu.Lock()
	e := t.entries[key]
	delete(t.entries, key)
	delete(t.publicOrigins, key)
	t.mu.Unlock()
	if e != nil {
		e.tr.CloseIdleConnections()
	}
}

func (t *Transports) rememberPublic(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.tick++
	t.publicOrigins[key] = t.tick
	for len(t.publicOrigins) > maxPublicOrigins {
		dropOldest(t.publicOrigins)
	}
}

// evictLocked closes the least recently used transport.
func (t *Transports) evictLocked() {
	var (
		oldest string
		e      *transportEntry
	)
	for k, v := range t.entries {
		if e == nil || v.used < e.used {
			oldest, e = k, v
		}
	}
	delete(t.entries, oldest)
	e.tr.CloseIdleConnections()
}

func dropOldest(m map[string]uint64) {
	var (
		oldest string
		used   uint64
	)
	for k, v := range m {
		if oldest == "" || v < used {
			oldest, used = k, v
		}
	}
	delete(m, oldest)
}

// Close closes the idle connections of all transports. Later calls of Get
// still work, and keep the origins found public.
func (t *Transports) Close() {
	t.mu.Lock()
	entries := t.entries
	t.entries = map[string]*transportEntry{}
	t.mu.Unlock()
	for _, e := range entries {
		e.tr.CloseIdleConnections()
	}
}

// CheckRedirect is the redirect policy of [http.Client], which also refuses
// a redirect from https to http.
func CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return ErrInsecureRedirect
	}
	return nil
}

// LimitResponses returns rt with response bodies limited to n bytes. An
// event stream that the request asked for isn't limited as a whole, because
// it lasts as long as its task; each of its events is limited to n bytes.
func LimitResponses(rt http.RoundTripper, n int64) http.RoundTripper {
	return &limitTransport{base: rt, n: n}
}

type limitTransport struct {
	base http.RoundTripper
	n    int64
}

func (t *limitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	tooLarge := fmt.Errorf("%w: over %d bytes", ErrResponseTooLarge, t.n)
	if isEventStream(resp.Header.Get("Content-Type")) && acceptsEventStream(r.Header.Values("Accept")) {
		resp.Body = &eventLimitedBody{ReadCloser: resp.Body, max: t.n, lineStart: true, err: fmt.Errorf("%w: an event over %d bytes", ErrResponseTooLarge, t.n)}
		return resp, nil
	}
	if resp.ContentLength > t.n {
		return nil, errors.Join(tooLarge, resp.Body.Close())
	}
	resp.Body = &limitedBody{ReadCloser: resp.Body, left: t.n, err: tooLarge}
	return resp, nil
}

func isEventStream(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "text/event-stream"
}

func acceptsEventStream(accept []string) bool {
	for _, v := range accept {
		for part := range strings.SplitSeq(v, ",") {
			if isEventStream(strings.TrimSpace(part)) {
				return true
			}
		}
	}
	return false
}

// eventLimitedBody limits the bytes of each event of an event stream, which
// ends at a blank line.
type eventLimitedBody struct {
	io.ReadCloser
	max int64
	err error

	// size counts the bytes of the current event, line breaks left out.
	size int64
	// lineStart is set at the start of a line, and afterCR after a CR, so
	// that the LF of a CRLF doesn't end another line.
	lineStart, afterCR bool
	failed             bool
}

func (b *eventLimitedBody) Read(p []byte) (int, error) {
	if b.failed {
		return 0, b.err
	}
	n, err := b.ReadCloser.Read(p)
	for _, c := range p[:n] {
		switch {
		case c == '\n' && b.afterCR:
			b.afterCR = false
		case c == '\r' || c == '\n':
			if b.lineStart {
				b.size = 0
			}
			b.lineStart, b.afterCR = true, c == '\r'
		default:
			b.lineStart, b.afterCR = false, false
			b.size++
			if b.size > b.max {
				b.failed = true
				return 0, b.err
			}
		}
	}
	return n, err
}

type limitedBody struct {
	io.ReadCloser
	left int64
	err  error
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		var probe [1]byte
		n, err := b.ReadCloser.Read(probe[:])
		if n > 0 {
			return 0, b.err
		}
		return 0, err
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}
