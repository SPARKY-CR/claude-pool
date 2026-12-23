// Package netutil provides a DialContext that survives broken
// system DNS, notably Android/Termux where Go's resolver may try
// [::1]:53 and get connection refused while curl works through
// $PREFIX/etc/resolv.conf. System dialing is tried first; only a
// DNS failure retries through nameservers from resolv.conf files
// ($PREFIX/etc/resolv.conf, then /etc/resolv.conf), falling back
// to public resolvers when no file yields one.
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
		if s != "" && net.ParseIP(s) != nil && !seen[s] {
			seen[s] = true
			out = append(out, s)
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
	for _, s := range publicDNS {
		add(s)
	}
	return out
}

// Resolver returns a pure-Go resolver dialing the nameservers above.
func Resolver() *net.Resolver {
	servers := Nameservers()
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			var lastErr error
			d := net.Dialer{Timeout: 5 * time.Second}
			for _, s := range servers {
				conn, err := d.DialContext(ctx, network, net.JoinHostPort(s, "53"))
				if err == nil {
					return conn, nil
				}
				lastErr = err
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
	d := net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(ctx, network, addr)
	if err == nil || !isDNSError(err) {
		return conn, err
	}
	d2 := net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second, Resolver: Resolver()}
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
