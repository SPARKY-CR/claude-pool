// Package netutil provides a DialContext that survives broken
// system DNS, notably Android/Termux where Go's resolver may try
// [::1]:53 and get connection refused while curl works through
// $PREFIX/etc/resolv.conf. System dialing is tried first; only a
// DNS failure retries through nameservers from resolv.conf files
// ($PREFIX/etc/resolv.conf, then /etc/resolv.conf), falling back
// to public resolvers when no file yields one. Public fallback
// means DNS queries for claude.ai may go to 8.8.8.8/1.1.1.1 when
// system DNS is broken; set CLAUDE_PUBLIC_DNS=off to forbid that
// (queries then only use configured nameservers).
package netutil

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var publicDNS = []string{"8.8.8.8", "1.1.1.1", "8.8.4.4"}

// Nameservers returns configured nameservers, public fallback last.
func Nameservers() []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		// Canonical form dedupes 8.8.8.8 vs 008.008.008.008
		// spellings; cap the list so a hostile resolv.conf
		// cannot make every lookup try dozens of servers.
		if ip := net.ParseIP(s); ip != nil && len(out) < 4 {
			canon := ip.String()
			if !seen[canon] {
				seen[canon] = true
				out = append(out, canon)
			}
		}
	}
	var files []string
	if p := os.Getenv("PREFIX"); p != "" {
		files = append(files, filepath.Join(p, "etc", "resolv.conf"))
	}
	files = append(files, "/etc/resolv.conf")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(strings.TrimSpace(line))
			if len(fields) >= 2 && fields[0] == "nameserver" {
				add(fields[1])
			}
		}
		if len(out) > 0 {
			break
		}
	}
	if publicDNSEnabled() {
		for _, s := range publicDNS {
			add(s)
		}
	}
	return out
}

func publicDNSEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CLAUDE_PUBLIC_DNS"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// Resolver returns a pure-Go resolver dialing the nameservers above.
func Resolver() *net.Resolver {
	servers := Nameservers()
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			// Only DNS transports, matching address family, and
			// the port the resolver asked for (usually 53).
			port := "53"
			if _, p, err := net.SplitHostPort(address); err == nil && p != "" {
				port = p
			}
			var lastErr error
			d := net.Dialer{Timeout: 5 * time.Second}
			for _, s := range servers {
				ip := net.ParseIP(s)
				is6 := ip != nil && ip.To4() == nil
				if strings.HasSuffix(network, "4") && is6 ||
					strings.HasSuffix(network, "6") && !is6 {
					continue
				}
				conn, err := d.DialContext(ctx, network, net.JoinHostPort(s, port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
				if ctx.Err() != nil {
					break
				}
			}
			if lastErr == nil {
				lastErr = &net.DNSError{Err: "no nameserver for network " + network, IsTemporary: true}
			}
			return nil, lastErr
		},
	}
}

func isDNSError(err error) bool {
	var de *net.DNSError
	return errors.As(err, &de)
}

// DialContext dials with the system resolver first and retries
// once through the fallback resolver on a DNS failure.
func DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(ctx, network, addr)
	if err == nil || !isDNSError(err) || ctx.Err() != nil {
		return conn, err
	}
	// IP literals never need DNS; a failure there is not a DNS
	// failure and must not trigger fallback queries.
	if host, _, herr := net.SplitHostPort(addr); herr == nil &&
		net.ParseIP(strings.Trim(host, "[]")) != nil {
		return conn, err
	}
	d2 := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Resolver: Resolver()}
	return d2.DialContext(ctx, network, addr)
}

// LookupIP resolves with the system resolver, falling back as above.
func LookupIP(ctx context.Context, network, host string) ([]net.IP, error) {
	ips, err := net.DefaultResolver.LookupIP(ctx, network, host)
	if err == nil || !isDNSError(err) {
		return ips, err
	}
	return Resolver().LookupIP(ctx, network, host)
}
