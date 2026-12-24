package transport

import (
	"errors"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"claude/internal/config"
)

// WARP egress modes. Cloudflare WARP (warp-cli in proxy mode)
// exposes a local SOCKS5 proxy, by default 127.0.0.1:40000.
// Routing egress through it gives requests a Cloudflare WARP
// address, which passes Cloudflare challenges that block some
// datacenter/phone addresses. Off by default: without WARP the
// tool behaves exactly as before.
//
//   - off:  never use WARP (default).
//   - on:   always egress through the WARP proxy.
//   - auto: direct first; only a Cloudflare block is retried
//     once through WARP. Rate limits, bad cookies and network
//     errors are never retried through WARP.
//
// Set with --warp off|on|auto (saved), CLAUDE_WARP, or warp= in
// ~/.claude_cli.conf. The proxy endpoint defaults to
// socks5h://127.0.0.1:40000 (warp-cli proxy mode); override with
// --warp-proxy, CLAUDE_WARP_PROXY, or warp_proxy= in the config.
// An explicit --proxy always wins over WARP.
//
// Termux/Android honesty: warp-cli does not run there and the
// WARP app is a VPN with no local proxy endpoint, so --warp has
// nothing to connect to on a phone unless another app provides
// a local SOCKS5/HTTP proxy (then use --proxy, or point
// --warp-proxy at it). With the WARP app VPN on, plain direct
// mode already egresses through WARP.
const (
	WarpOff  = "off"
	WarpOn   = "on"
	WarpAuto = "auto"

	DefaultWarpProxy = "socks5h://127.0.0.1:40000"
)

// ValidWarpMode reports whether m is off, on or auto.
func ValidWarpMode(m string) bool {
	return m == WarpOff || m == WarpOn || m == WarpAuto
}

// ResolveWarp returns the effective WARP mode and proxy endpoint.
// An unrecognized saved/env mode resolves to off rather than
// breaking every command; the CLI flag validates strictly.
func ResolveWarp() (mode, proxy string) {
	mode = strings.ToLower(strings.TrimSpace(os.Getenv("CLAUDE_WARP")))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(config.Get("warp")))
	}
	if !ValidWarpMode(mode) {
		mode = WarpOff
	}
	proxy = strings.TrimSpace(os.Getenv("CLAUDE_WARP_PROXY"))
	if proxy == "" {
		proxy = strings.TrimSpace(config.Get("warp_proxy"))
	}
	if proxy == "" {
		proxy = DefaultWarpProxy
	}
	return mode, proxy
}

// SaveWarp persists the mode (and a non-default proxy endpoint).
func SaveWarp(mode, proxy string) error {
	changes := map[string]string{"warp": mode}
	if proxy != "" && proxy != DefaultWarpProxy {
		changes["warp_proxy"] = proxy
	}
	return config.SetMany(changes)
}

// WarpImpersonateURL is the warp-routed sidecar the auto-start
// spawned ("" when none). The sidecar package sets the env var.
func WarpImpersonateURL() string {
	v := strings.TrimSuffix(strings.TrimSpace(os.Getenv("CLAUDE_WARP_IMPERSONATE_URL")), "/")
	if v == "" {
		v = strings.TrimSuffix(strings.TrimSpace(config.Get("warp_impersonate_url")), "/")
	}
	if v == "off" || v == "none" {
		return ""
	}
	return v
}

// WarpStatus is the one-line status shown in setup/serve/accounts.
func WarpStatus() string {
	mode, proxy := ResolveWarp()
	switch mode {
	case WarpOn:
		return "on via " + MaskProxy(proxy)
	case WarpAuto:
		return "auto (direct first; WARP only after a Cloudflare block) via " + MaskProxy(proxy)
	default:
		return "off (enable: --warp auto or --warp on; needs local WARP proxy)"
	}
}

// IsCloudflareBlock reports whether err is a Cloudflare challenge
// block (the only failure auto mode retries through WARP).
func IsCloudflareBlock(err error) bool {
	var te *Error
	return errors.As(err, &te) && te.CF
}

// WarpProxyReachable reports whether something answers TCP at the
// WARP proxy endpoint. Setup probes it before validating so a
// missing WARP proxy is a clear, early error instead of a
// Cloudflare-block message after the cookie paste.
func WarpProxyReachable(proxy string) bool {
	u, err := url.Parse(proxy)
	if err != nil || u.Host == "" {
		return false
	}
	conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// WarpUnreachableError is the one clear error for a WARP proxy
// that is not answering, with the exact fixes (warp-cli proxy
// mode defaults to 40000; wireproxy setups often use 1081).
func WarpUnreachableError(proxy string) error {
	return &Error{Msg: "WARP proxy unreachable: " + MaskProxy(proxy) + ". Start WARP in proxy mode (warp-cli mode proxy; warp-cli connect), or point --warp-proxy at your WARP SOCKS5 endpoint (wireproxy often socks5h://127.0.0.1:1081), or use --warp off."}
}
