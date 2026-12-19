// Package access decides which client addresses may reach the server.
//
// An allow list holds IP addresses, CIDR ranges and host names. Host names
// are resolved at start and again at a fixed interval, so a host whose
// address changes keeps access. An empty list allows every address (tokens
// are still required).
//
// Behind a reverse proxy, the client address is taken from X-Forwarded-For
// only when the connection comes from a trusted proxy: the header is read
// from the right, skipping trusted proxies, and the first other address is
// the client. Without trusted proxies the header is ignored, so a client
// cannot claim another address.
package access

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var hostRe = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*\.?$`)

// Resolver looks up the addresses of a host name.
type Resolver func(ctx context.Context, host string) ([]netip.Addr, error)

// DefaultResolver uses the system resolver.
func DefaultResolver(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// List is an allow list. The zero value and a list built from no entries
// allow everything.
type List struct {
	prefixes []netip.Prefix
	hosts    []string
	proxies  []netip.Prefix
	resolve  Resolver
	log      *slog.Logger

	resolved atomic.Pointer[map[netip.Addr]string] // address -> host name it came from
	mu       sync.Mutex
}

// Parse builds a list from entries (IP, CIDR or host name) and trusted
// proxy entries (IP or CIDR).
func Parse(allow, trustedProxies []string, resolve Resolver, log *slog.Logger) (*List, error) {
	if resolve == nil {
		resolve = DefaultResolver
	}
	if log == nil {
		log = slog.Default()
	}
	l := &List{resolve: resolve, log: log}
	empty := map[netip.Addr]string{}
	l.resolved.Store(&empty)
	for _, e := range allow {
		e = strings.TrimSpace(e)
		switch p, kind, err := prefix(e); {
		case err == nil:
			l.prefixes = append(l.prefixes, p)
		case kind == "host":
			l.hosts = append(l.hosts, strings.TrimSuffix(strings.ToLower(e), "."))
		default:
			return nil, err
		}
	}
	for _, e := range trustedProxies {
		p, _, err := prefix(strings.TrimSpace(e))
		if err != nil {
			return nil, fmt.Errorf("trusted proxy %q: use an IP address or a CIDR range", e)
		}
		l.proxies = append(l.proxies, p)
	}
	return l, nil
}

// prefix reads an IP or CIDR; kind "host" means it looks like a host name.
func prefix(e string) (netip.Prefix, string, error) {
	if e == "" {
		return netip.Prefix{}, "", fmt.Errorf("empty entry")
	}
	if strings.Contains(e, "/") {
		p, err := netip.ParsePrefix(e)
		if err != nil {
			return netip.Prefix{}, "", fmt.Errorf("%q: not a valid CIDR range", e)
		}
		return p.Masked(), "cidr", nil
	}
	if a, err := netip.ParseAddr(e); err == nil {
		a = a.Unmap()
		return netip.PrefixFrom(a, a.BitLen()), "ip", nil
	}
	if hostRe.MatchString(e) && strings.ContainsAny(e, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		return netip.Prefix{}, "host", fmt.Errorf("host")
	}
	return netip.Prefix{}, "", fmt.Errorf("%q: use an IP address, a CIDR range or a host name", e)
}

// Open reports whether the list allows every address.
func (l *List) Open() bool {
	return l == nil || len(l.prefixes) == 0 && len(l.hosts) == 0
}

// Hosts returns the host names in the list.
func (l *List) Hosts() []string { return append([]string(nil), l.hosts...) }

// Refresh resolves the host names again. A host that cannot be resolved
// keeps the addresses it had, so a short DNS outage does not lock clients out.
func (l *List) Refresh(ctx context.Context) {
	if l == nil || len(l.hosts) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	old := *l.resolved.Load()
	next := map[netip.Addr]string{}
	for _, h := range l.hosts {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		addrs, err := l.resolve(rctx, h)
		cancel()
		if err != nil || len(addrs) == 0 {
			kept := 0
			for a, from := range old {
				if from == h {
					next[a] = h
					kept++
				}
			}
			l.log.Warn("allowed host could not be resolved; keeping its previous addresses", "host", h, "kept", kept, "error", err)
			continue
		}
		for _, a := range addrs {
			next[a.Unmap()] = h
		}
	}
	l.resolved.Store(&next)
}

// Run refreshes the host names every interval until ctx ends.
func (l *List) Run(ctx context.Context, every time.Duration) {
	if l == nil || len(l.hosts) == 0 || every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.Refresh(ctx)
		}
	}
}

// Allowed reports whether an address may connect.
func (l *List) Allowed(a netip.Addr) bool {
	if l.Open() {
		return true
	}
	a = a.Unmap()
	for _, p := range l.prefixes {
		if p.Contains(a) {
			return true
		}
	}
	_, ok := (*l.resolved.Load())[a]
	return ok
}

func (l *List) trusted(a netip.Addr) bool {
	for _, p := range l.proxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// HasProxies reports whether trusted proxies are configured.
func (l *List) HasProxies() bool { return l != nil && len(l.proxies) > 0 }

// Client returns the address of the client that made the request.
func (l *List) Client(r *http.Request) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	peer := ap.Addr().Unmap()
	if l == nil || !l.trusted(peer) {
		return peer, true
	}
	var hops []string
	for _, h := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(h, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			return netip.Addr{}, false // a malformed hop: do not guess
		}
		a = a.Unmap()
		if !l.trusted(a) {
			return a, true
		}
	}
	return peer, true
}

// Listener closes connections from addresses the list does not allow,
// before any byte (or TLS handshake) is read. Use it only where the client
// address is the connection's address (no reverse proxy in front).
func (l *List) Listener(ln net.Listener, denied func(netip.Addr)) net.Listener {
	if l.Open() {
		return ln
	}
	return &filtered{Listener: ln, l: l, denied: denied}
}

type filtered struct {
	net.Listener
	l      *List
	denied func(netip.Addr)
}

func (f *filtered) Accept() (net.Conn, error) {
	for {
		c, err := f.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ap, perr := netip.ParseAddrPort(c.RemoteAddr().String())
		if perr == nil && f.l.Allowed(ap.Addr()) {
			return c, nil
		}
		if f.denied != nil && perr == nil {
			f.denied(ap.Addr().Unmap())
		}
		c.Close()
	}
}
