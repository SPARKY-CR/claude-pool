package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"claude/internal/config"
)

// Optional browser-fingerprint sidecar (impersonate_proxy.py, curl_cffi).
// When enabled, Claude web requests go to a localhost Python sidecar
// that replays them with a real browser TLS/HTTP fingerprint, which
// passes Cloudflare checks that block plain Go requests from
// datacenter IPs. Default off; direct behavior is unchanged.
//
// Enable with --impersonate http://127.0.0.1:8790, the
// CLAUDE_IMPERSONATE_URL env var, or impersonate_url in the config.
// The sidecar URL must be loopback: cookie headers pass through it,
// so they must never leave this machine except to claude.ai.

func ImpersonateTokenPath() string {
	return filepath.Join(config.Home(), ".claude_impersonate_token")
}

// ResolveImpersonate returns the sidecar base URL, or "" when off.
// "off"/"none" explicitly disable it.
func ResolveImpersonate(explicit string) string {
	v := explicit
	if v == "" {
		v = os.Getenv("CLAUDE_IMPERSONATE_URL")
	}
	if v == "" {
		v = config.Get("impersonate_url")
	}
	v = strings.TrimSuffix(strings.TrimSpace(v), "/")
	if v == "off" || v == "none" {
		return ""
	}
	return v
}

// ResolveImpersonateToken reads the shared local token: env first,
// then the token file the sidecar creates (chmod 600).
func ResolveImpersonateToken() string {
	if v := os.Getenv("CLAUDE_IMPERSONATE_TOKEN"); v != "" {
		return v
	}
	config.TightenPrivate(ImpersonateTokenPath())
	b, err := os.ReadFile(ImpersonateTokenPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// ValidImpersonateURL reports whether raw is an http(s) loopback URL
// safe to send cookie headers to.
func ValidImpersonateURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// sidecarClient is shared by every sidecar request (C-03). A
// fresh http.Transport per request was never closed, so each
// keep-alive connection pinned its read/write goroutines and a
// file descriptor forever; in serve mode they grew without
// bound. One pooled transport reuses connections to the (at
// most two: normal + WARP) loopback sidecars and reaps idle
// ones. No ResponseHeaderTimeout/Client.Timeout here: streaming
// replies are idle-bounded in Stream and non-streaming calls are
// total-bounded in do(), and a header cap here would kill a slow
// first token that those bounds would allow.
var sidecarTransport = &http.Transport{
	DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
	IdleConnTimeout:     90 * time.Second,
	MaxIdleConns:        8,
	MaxIdleConnsPerHost: 4,
}

var sidecarClient = &http.Client{Transport: sidecarTransport}

type forwardRequest struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	BodyB64 string            `json:"body_b64,omitempty"`
}

// doViaSidecar sends the request envelope to the sidecar and returns
// the upstream response with its body still streaming.
func (c *Client) doViaSidecar(ctx context.Context, method, target string, header http.Header, payload []byte) (*http.Response, error) {
	return c.doViaSidecarURL(ctx, method, target, header, payload, c.Impersonate)
}

func (c *Client) doViaSidecarURL(ctx context.Context, method, target string, header http.Header, payload []byte, sidecarURL string) (*http.Response, error) {
	if !ValidImpersonateURL(sidecarURL) {
		return nil, &Error{Msg: "Error: impersonate sidecar URL must be loopback, e.g. http://127.0.0.1:8790."}
	}
	flat := map[string]string{}
	for k, vs := range header {
		flat[k] = strings.Join(vs, ", ")
	}
	if id := RequestIDFrom(ctx); id != "" {
		// Sidecar-only correlation header; the sidecar logs it
		// and strips it before forwarding upstream.
		flat["X-Claude-Gateway-Request-Id"] = id
	}
	env := forwardRequest{Method: method, URL: target, Headers: flat}
	if len(payload) > 0 {
		env.BodyB64 = base64.StdEncoding.EncodeToString(payload)
	}
	b, _ := json.Marshal(env)
	req, err := http.NewRequestWithContext(ctx, "POST", sidecarURL+"/forward", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.ImpersonateToken != "" {
		req.Header.Set("X-Impersonate-Token", c.ImpersonateToken)
	}
	resp, err := sidecarClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			// Client disconnect or upstream timeout: closing the
			// sidecar connection is the cancellation signal.
			return nil, ctx.Err()
		}
		return nil, &Error{Msg: "Impersonate sidecar unreachable at " + sidecarURL + ". Start it first: python3 lib/impersonate_proxy.py"}
	}
	if resp.Header.Get("X-Impersonate-Error") != "" {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, &Error{Msg: "Impersonate sidecar rejected the local token. Restart the sidecar and this tool so both read ~/.claude_impersonate_token."}
		}
		return nil, &Error{Msg: "Impersonate sidecar error (HTTP " + resp.Status + "). Check the sidecar window."}
	}
	return resp, nil
}
