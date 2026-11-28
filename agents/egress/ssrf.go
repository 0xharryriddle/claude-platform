package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// Resolver is net.DefaultResolver in production, a stub in tests.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Guard is the connect-time SSRF check (after MLflow's gateway): the
// destination is vetted after DNS resolution and the connection goes to the
// vetted address, so DNS rebinding cannot swap in an internal one. IP
// literals are checked the same way. Exceptions are operator-configured.
type Guard struct {
	Resolver   Resolver
	Exceptions []netip.Prefix
}

var extraBlocked = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), // benchmarking
	netip.MustParsePrefix("255.255.255.255/32"),
}

func (g Guard) blocked(ip netip.Addr) bool {
	ip = ip.Unmap()
	for _, p := range g.Exceptions {
		if p.Contains(ip) {
			return false
		}
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, p := range extraBlocked {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func refuseSSRF(host string, ip netip.Addr) error {
	return &errRefused{status: http.StatusForbidden, decision: "denied_ssrf",
		msg: fmt.Sprintf("destination %s resolves to %s, which is not a public address", host, ip)}
}

// Resolve returns the address to connect to, or a denied_ssrf refusal if
// the host is, or resolves to, any non-public address.
func (g Guard) Resolve(ctx context.Context, host string) (netip.Addr, error) {
	host = strings.Trim(host, "[]")
	if ip, err := netip.ParseAddr(host); err == nil {
		if g.blocked(ip) {
			return netip.Addr{}, refuseSSRF(host, ip)
		}
		return ip, nil
	}
	ips, err := g.Resolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return netip.Addr{}, &errRefused{status: http.StatusBadGateway, decision: "upstream_error",
			msg: "cannot resolve " + host}
	}
	for _, ip := range ips { // one internal address is enough to refuse (mixed answers)
		if g.blocked(ip) {
			return netip.Addr{}, refuseSSRF(host, ip)
		}
	}
	return ips[0].Unmap(), nil
}

// GuardedTransport dials only addresses the guard approved.
func GuardedTransport(g Guard) *http.Transport {
	if g.Resolver == nil {
		g.Resolver = net.DefaultResolver
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ip, err := g.Resolve(ctx, host)
		if err != nil {
			return nil, err
		}
		return d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	return t
}
