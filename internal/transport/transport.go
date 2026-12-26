package transport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"claude/internal/config"
	"claude/internal/netutil"
)

const BaseURL = "https://claude.ai"

// DefaultUA must match the sidecar's pinned impersonate target
// (impersonate_proxy.py DEFAULT_IMPERSONATE). Claiming Chrome/131
// over a chrome154 TLS/HTTP2 fingerprint is a mismatch Cloudflare
// scores; bump both together.
const DefaultUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36"

type requestIDKey struct{}

// WithRequestID tags ctx with the gateway request id. It is sent
// only to the local impersonate sidecar (which logs it and strips
// it before forwarding), never to claude.ai, so gateway and
// sidecar log lines for one request can be matched.
func WithRequestID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, requestIDKey{}, id)
}

func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

type Error struct {
	Msg        string
	Status     int
	RetryAfter string
	CF         bool
	// AuthInvalid is set only on explicit evidence the session
	// itself is dead (401, or a 403 body saying the session/
	// cookie is invalid/expired or authentication is required).
	// A bare 403 is usually Cloudflare/WAF/network, not a dead
	// cookie, and must never bench the account as invalid.
	AuthInvalid bool
	// RateHeaders carries every rate-limit related response
	// header (Retry-After, X-RateLimit-*, Anthropic-Ratelimit-*,
	// RateLimit-*), so a reset time Claude ever sends is kept.
	RateHeaders map[string]string
}

// RateLimitHeaders filters a response header set to rate-limit
// related entries only.
func RateLimitHeaders(h http.Header) map[string]string {
	var out map[string]string
	for k, vs := range h {
		lk := strings.ToLower(k)
		if lk == "retry-after" || strings.Contains(lk, "ratelimit") ||
			strings.Contains(lk, "rate-limit") {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = strings.Join(vs, ", ")
		}
	}
	return out
}

func (e *Error) Error() string { return e.Msg }

// authInvalidMarkers are explicit session-dead phrases. Generic
// "invalid" is deliberately absent: "invalid model/request" 403s
// say nothing about the cookie.
var authInvalidMarkers = []string{
	"invalid session", "session expired", "session has expired",
	"session is expired", "invalid_session", "session_invalid",
	"expired session", "invalid cookie", "cookie expired",
	"invalid authentication", "authentication required",
	"not authenticated", "unauthorized", "invalid credentials",
	"login required", "please log in", "sign in to continue",
	"sessionkey is invalid", "invalid sessionkey",
}

// AuthInvalidEvidence reports whether an upstream error body
// explicitly says the session/cookie is dead.
func AuthInvalidEvidence(body string) bool {
	low := strings.ToLower(body)
	for _, m := range authInvalidMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// IsAuthInvalid reports whether err proves the cookie is dead:
// a 401, or a 403 carrying explicit auth-invalid evidence.
func IsAuthInvalid(err error) bool {
	var te *Error
	return errors.As(err, &te) &&
		(te.Status == 401 || (te.Status == 403 && te.AuthInvalid))
}

func Diagnose(status int, cf bool, retry string) string {
	return diagnose(status, cf, retry, false)
}

func diagnose(status int, cf bool, retry string, authInvalid bool) string {
	if status == 403 && cf {
		return "Cloudflare blocked the request. Copy a fresh cf_clearance cookie from the same browser and connection, then run setup."
	}
	if status == 401 || (status == 403 && authInvalid) {
		return "The cookie is invalid or expired. Sign in again, copy a fresh sessionKey, then run setup."
	}
	if status == 403 {
		return "Claude refused the request (HTTP 403). This is usually a Cloudflare/WAF or network block, not proof the cookie is dead. Try again, or copy a fresh cf_clearance cookie from the same browser and connection."
	}
	if status == 429 {
		if retry != "" {
			return "Rate limit reached. Wait about " + retry + " seconds."
		}
		return "Rate limit reached. Wait a few minutes."
	}
	if status >= 500 && status < 600 {
		return "Claude server error. Wait a few minutes and try again."
	}
	return fmt.Sprintf("Request failed (HTTP %d). Try again.", status)
}

func UUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---- proxy ----
func MaskProxy(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme == "" {
		return "(invalid proxy)"
	}
	return u.Scheme + "://" + u.Host
}
func ValidProxy(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return true
	}
	return false
}
func ResolveProxy(explicit string) string {
	// "off"/"none" explicitly means no proxy: it must override a
	// stale saved proxy, otherwise setup choosing WARP (or no
	// proxy) silently keeps egressing through the old proxy and
	// the WARP auto-retry never runs (proxy wins).
	if explicit == "off" || explicit == "none" {
		return ""
	}
	if explicit != "" {
		return explicit
	}
	if v := os.Getenv("CLAUDE_PROXY"); v != "" {
		if v == "off" || v == "none" {
			return ""
		}
		return v
	}
	if v := config.Get("proxy"); v != "" {
		if v == "off" || v == "none" {
			return ""
		}
		return v
	}
	b, err := os.ReadFile(config.ProxyPath())
	if err == nil {
		return strings.TrimSpace(string(b))
	}
	return ""
}

// GlobalProxy is the one proxy for every account, set once with
// `claude proxy <url>` (or CLAUDE_PROXY / saved config). Setup
// never asks for it per account.
func GlobalProxy() string { return ResolveProxy("") }

// AccountProxy returns the per-account override ("" = none set,
// "off" = direct for this account only).
func AccountProxy(account string) string {
	if account == "" {
		return ""
	}
	return strings.TrimSpace(config.Get("proxy_" + account))
}

// SaveAccountProxy sets/clears one account's override. "off"
// forces direct for that account; "" removes the override so the
// global proxy applies again.
func SaveAccountProxy(account, raw string) error {
	if account == "" {
		return &Error{Msg: "Error: account name required for a per-account proxy."}
	}
	if raw != "" && raw != "off" && !ValidProxy(raw) {
		return &Error{Msg: "Error: bad proxy address. Use socks5h://127.0.0.1:1080 or http://host:port."}
	}
	return config.Set("proxy_"+account, raw)
}

// ResolveAccountProxy: explicit --proxy for this run wins, then
// the account's own override, then the one global proxy.
func ResolveAccountProxy(account, explicit string) string {
	if explicit != "" {
		return ResolveProxy(explicit)
	}
	if v := AccountProxy(account); v != "" {
		if v == "off" || v == "none" {
			return ""
		}
		if ValidProxy(v) {
			return v
		}
		return ""
	}
	return GlobalProxy()
}

// ProxyStatus is the one-line global proxy display for
// setup/serve/accounts.
func ProxyStatus() string {
	if v := GlobalProxy(); v != "" {
		return MaskProxy(v) + " (global, all accounts; change: claude proxy <url|off>)"
	}
	return "off (global; set once for all accounts: claude proxy socks5h://host:port)"
}

func SaveProxy(raw string) error {
	if raw == "" || raw == "off" {
		os.Remove(config.ProxyPath())
		return config.Set("proxy", "")
	}
	if err := config.WritePrivate(config.ProxyPath(), []byte(raw+"\n")); err != nil {
		return err
	}
	return config.Set("proxy", raw)
}

// socksHandshakeTimeout bounds the SOCKS5 greeting/auth/connect
// exchange when the caller's ctx has no (or a later) deadline. A
// proxy that accepts TCP but never answers must not hang a request
// forever (C-02). A var so tests can shrink it.
var socksHandshakeTimeout = 15 * time.Second

func socksDial(proxyURL *url.URL, remoteDNS bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("proxy: bad port %q", portStr)
		}
		user := ""
		pass := ""
		if proxyURL.User != nil {
			user = proxyURL.User.Username()
			pass, _ = proxyURL.User.Password()
		}
		// SOCKS5 length fields are one byte; reject instead of
		// wrapping byte(len(...)) into a corrupt handshake (C-25).
		if len(user) > 255 || len(pass) > 255 {
			return nil, fmt.Errorf("proxy: username/password too long")
		}
		if remoteDNS && net.ParseIP(host) == nil && len(host) > 255 {
			return nil, fmt.Errorf("proxy: hostname too long")
		}
		conn, err := netutil.DialContext(ctx, "tcp", proxyURL.Host)
		if err != nil {
			return nil, err
		}
		// Bound the whole handshake: the earlier of the ctx
		// deadline and socksHandshakeTimeout from now. A watcher
		// also closes the conn on ctx cancellation without a
		// deadline (client disconnect), which a deadline alone
		// cannot express. Both are undone before returning a
		// usable conn.
		deadline := time.Now().Add(socksHandshakeTimeout)
		ctxBound := false
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
			ctxBound = true
		}
		_ = conn.SetDeadline(deadline)
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				conn.Close()
			case <-done:
			}
		}()
		fail := func(e error) (net.Conn, error) {
			conn.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// The conn deadline IS the ctx deadline, so the i/o
			// timeout can fire a hair before ctx.Err() is set;
			// report it as the deadline it is, not a raw timeout.
			if ctxBound {
				var ne net.Error
				if errors.As(e, &ne) && ne.Timeout() {
					return nil, context.DeadlineExceeded
				}
			}
			return nil, e
		}
		write := func(b []byte) error {
			_, err := conn.Write(b)
			return err
		}
		if user != "" {
			err = write([]byte{5, 2, 0, 2})
		} else {
			err = write([]byte{5, 1, 0})
		}
		if err != nil {
			return fail(err)
		}
		buf := make([]byte, 2)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return fail(err)
		}
		if buf[0] != 5 {
			return fail(fmt.Errorf("proxy refused (bad SOCKS version %d)", buf[0]))
		}
		if buf[1] == 2 {
			if user == "" {
				return fail(fmt.Errorf("proxy requires auth but none was given"))
			}
			auth := append([]byte{1, byte(len(user))}, user...)
			auth = append(auth, byte(len(pass)))
			auth = append(auth, pass...)
			if err := write(auth); err != nil {
				return fail(err)
			}
			if _, err := io.ReadFull(conn, buf); err != nil {
				return fail(err)
			}
			if buf[1] != 0 {
				return fail(fmt.Errorf("proxy auth failed"))
			}
		} else if buf[1] != 0 {
			return fail(fmt.Errorf("proxy refused"))
		}
		var req []byte
		if ip := net.ParseIP(host); ip != nil {
			if ip4 := ip.To4(); ip4 != nil {
				req = append([]byte{5, 1, 0, 1}, ip4...)
			} else {
				req = append([]byte{5, 1, 0, 4}, ip.To16()...)
			}
		} else if remoteDNS {
			req = append([]byte{5, 1, 0, 3, byte(len(host))}, host...)
		} else {
			// Local DNS (socks5://): resolve both families, not
			// IPv4 only, so IPv6-only hosts still connect (C-25).
			ips, err := netutil.LookupIP(ctx, "ip", host)
			if err != nil || len(ips) == 0 {
				return fail(fmt.Errorf("dns failed"))
			}
			ip := ips[0]
			if ip4 := ip.To4(); ip4 != nil {
				req = append([]byte{5, 1, 0, 1}, ip4...)
			} else {
				req = append([]byte{5, 1, 0, 4}, ip.To16()...)
			}
		}
		pb := make([]byte, 2)
		binary.BigEndian.PutUint16(pb, uint16(port))
		req = append(req, pb...)
		if err := write(req); err != nil {
			return fail(err)
		}
		head := make([]byte, 4)
		if _, err := io.ReadFull(conn, head); err != nil {
			return fail(err)
		}
		if head[0] != 5 {
			return fail(fmt.Errorf("proxy connect failed (bad SOCKS version %d)", head[0]))
		}
		if head[1] != 0 {
			return fail(fmt.Errorf("proxy connect failed (%d)", head[1]))
		}
		var skip int
		switch head[3] {
		case 1:
			skip = 4
		case 4:
			skip = 16
		case 3:
			lb := make([]byte, 1)
			if _, err := io.ReadFull(conn, lb); err != nil {
				return fail(err)
			}
			skip = int(lb[0])
		default:
			return fail(fmt.Errorf("proxy connect failed (unknown address type %d)", head[3]))
		}
		if _, err := io.CopyN(io.Discard, conn, int64(skip+2)); err != nil {
			return fail(err)
		}
		// Handshake done: the conn must not inherit the
		// handshake deadline (it would kill a long stream).
		_ = conn.SetDeadline(time.Time{})
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		return conn, nil
	}
}

func httpClient(proxy string) (*http.Client, error) {
	tr := &http.Transport{ForceAttemptHTTP2: true, DialContext: netutil.DialContext,
		TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 45 * time.Second,
		IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 4}
	if proxy != "" {
		if !ValidProxy(proxy) {
			return nil, &Error{Msg: "Error: bad proxy address. Use socks5h://127.0.0.1:1080 or http://host:port."}
		}
		u, _ := url.Parse(proxy)
		switch u.Scheme {
		case "http", "https":
			tr.Proxy = http.ProxyURL(u)
		case "socks5":
			tr.DialContext = socksDial(u, false)
		case "socks5h":
			tr.DialContext = socksDial(u, true)
		}
	}
	return &http.Client{Transport: tr}, nil
}

// ---- cookies ----
var accountRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// chromeVersionRe is compiled once, not per request (C-36).
var chromeVersionRe = regexp.MustCompile(`Chrome/(\d+)`)

func ValidAccount(name string) bool { return accountRe.MatchString(name) }
func AccountFile(name string) string {
	return filepath.Join(config.Home(), ".claude_session_key_"+name)
}
func DefaultFile() string { return filepath.Join(config.Home(), ".claude_session_key") }
func ListAccounts() []string {
	ents, err := os.ReadDir(config.Home())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".claude_session_key_") {
			n := strings.TrimPrefix(e.Name(), ".claude_session_key_")
			if ValidAccount(n) && !e.IsDir() {
				out = append(out, n)
			}
		}
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

var cookieRe = regexp.MustCompile(`(sessionKeyLC|sessionKey|cf_clearance|anthropic-device-id|lastActiveOrg|_cfuvid|__cf_bm)=([^;\s'"]+)`)

func ParseCookieText(text string) (session, clearance string) {
	for _, m := range cookieRe.FindAllStringSubmatch(text, -1) {
		if m[1] == "sessionKey" && session == "" {
			session = m[2]
		}
		if m[1] == "cf_clearance" && clearance == "" {
			clearance = m[2]
		}
	}
	if session == "" && clearance == "" {
		raw := strings.Trim(strings.TrimSpace(text), `'"`)
		raw = strings.TrimSuffix(raw, ";")
		if raw != "" && !strings.ContainsAny(raw, " \t\n") && !strings.Contains(raw, "=") {
			session = raw
		}
	}
	return
}
func CookieHeader(session, clearance string) string {
	h := "sessionKey=" + session
	if clearance != "" {
		h += "; cf_clearance=" + clearance
	}
	return h
}
func ReadCookieFile(path string, explicit bool) (string, error) {
	config.TightenPrivate(path)
	b, err := os.ReadFile(path)
	if err != nil {
		if explicit {
			return "", &Error{Msg: "Cookie file not found: " + path + ". Run setup to save it."}
		}
		return "", nil
	}
	s, c := ParseCookieText(string(b))
	if s == "" {
		if explicit {
			return "", &Error{Msg: "Cookie file is empty: " + path + ". Run setup to save it."}
		}
		return "", nil
	}
	h := CookieHeader(s, c)
	// Preserve full-browser cookies when the user pasted them
	// (claude2api: full cookie behaves closest to the browser).
	seen := map[string]bool{"sessionKey": true, "cf_clearance": true}
	for _, m := range cookieRe.FindAllStringSubmatch(string(b), -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			h += "; " + m[1] + "=" + m[2]
		}
	}
	return h, nil
}
func ResolveCookie(cookieFile, account string) (string, error) {
	withCF := func(h string) string {
		cf := os.Getenv("CLAUDE_CF_CLEARANCE")
		if cf != "" && !strings.Contains(h, "cf_clearance=") {
			return h + "; cf_clearance=" + cf
		}
		return h
	}
	if cookieFile != "" {
		h, err := ReadCookieFile(cookieFile, true)
		return withCF(h), err
	}
	if account != "" {
		if !ValidAccount(account) {
			return "", &Error{Msg: "Invalid account name: " + account}
		}
		h, err := ReadCookieFile(AccountFile(account), true)
		if err != nil {
			return "", &Error{Msg: fmt.Sprintf("Account '%s' not found. Run setup first.", account)}
		}
		return withCF(h), nil
	}
	if v := os.Getenv("CLAUDE_SESSION_COOKIE"); v != "" {
		return withCF(v), nil
	}
	if v := os.Getenv("CLAUDE_SESSION_KEY"); v != "" {
		return withCF("sessionKey=" + v), nil
	}
	if v := os.Getenv("CLAUDE_SESSION_KEY_FILE"); v != "" {
		h, err := ReadCookieFile(v, true)
		return withCF(h), err
	}
	h, _ := ReadCookieFile(DefaultFile(), false)
	if h != "" {
		return withCF(h), nil
	}
	// Default chat auto-picks a pool account: named account files
	// (~/.claude_session_key_<name>) count even without --account.
	for _, name := range ListAccounts() {
		if h, _ := ReadCookieFile(AccountFile(name), false); h != "" {
			return withCF(h), nil
		}
	}
	return "", &Error{Msg: "No session cookie found. Run setup and paste your sessionKey."}
}

// ---- client ----
type Client struct {
	Cookie string
	Proxy  string
	Base   string
	HTTP   *http.Client
	// Impersonate is the localhost sidecar base URL ("" = off).
	Impersonate      string
	ImpersonateToken string
	// WarpMode is off|on|auto (see warp.go). WarpProxy is the
	// local WARP SOCKS5 endpoint; WarpImpersonate is the
	// warp-routed sidecar URL when one was auto-started.
	WarpMode        string
	WarpProxy       string
	WarpImpersonate string
	warpHTTP        *http.Client
	warpMu          sync.Mutex
}

func New(cookie, proxy string) (*Client, error) {
	return NewFull(cookie, proxy, "")
}

// NewFull is New with an explicit impersonate sidecar URL. Empty
// means resolve from env/config; "off" forces direct requests.
func NewFull(cookie, proxy, impersonate string) (*Client, error) {
	hc, err := httpClient(proxy)
	if err != nil {
		return nil, err
	}
	base := os.Getenv("CLAUDE_BASE_URL")
	if base == "" {
		base = BaseURL
	} else if u, err := url.Parse(base); err != nil || !((u.Scheme == "https" && u.Host == "claude.ai") ||
		(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"))) {
		return nil, &Error{Msg: "Error: CLAUDE_BASE_URL must be https://claude.ai."}
	}
	c := &Client{Cookie: cookie, Proxy: proxy, Base: strings.TrimSuffix(base, "/"), HTTP: hc}
	c.Impersonate = ResolveImpersonate(impersonate)
	c.WarpMode, c.WarpProxy = ResolveWarp()
	if c.WarpMode != WarpOff {
		if !ValidProxy(c.WarpProxy) {
			return nil, &Error{Msg: "Error: bad WARP proxy address. Use socks5h://127.0.0.1:40000 (warp-cli proxy mode) or --warp off."}
		}
		whc, err := httpClient(c.WarpProxy)
		if err != nil {
			return nil, err
		}
		c.warpHTTP = whc
		c.WarpImpersonate = WarpImpersonateURL()
		if c.WarpImpersonate != "" && !ValidImpersonateURL(c.WarpImpersonate) {
			return nil, &Error{Msg: "Error: WARP sidecar URL must be loopback, e.g. http://127.0.0.1:8791."}
		}
		if c.WarpMode == WarpOn && proxy == "" {
			// "On" must guarantee WARP egress: prefer the
			// warp-routed sidecar; without one, go direct
			// through the WARP proxy instead of a sidecar
			// whose upstream is unknown.
			if c.WarpImpersonate != "" {
				c.Impersonate = c.WarpImpersonate
			} else {
				c.Impersonate = ""
				c.HTTP = c.warpHTTP
				c.Proxy = c.WarpProxy
			}
		}
	}
	if c.Impersonate != "" {
		if !ValidImpersonateURL(c.Impersonate) {
			return nil, &Error{Msg: "Error: impersonate sidecar URL must be loopback, e.g. http://127.0.0.1:8790."}
		}
		c.ImpersonateToken = ResolveImpersonateToken()
	}
	return c, nil
}

// SetProxy switches the egress proxy at runtime (/proxy). Clearing
// it must restore the egress New would have chosen: with WARP on,
// "/proxy off" used to drop the client to a plain direct connection
// and silently leave WARP for the rest of the session (C-31).
func (c *Client) SetProxy(p string) error {
	if p == "" && c.WarpMode == WarpOn {
		old := c.HTTP
		if c.WarpImpersonate != "" {
			// Warp-routed sidecar carries the egress.
			hc, err := httpClient("")
			if err != nil {
				return err
			}
			c.Impersonate = c.WarpImpersonate
			c.Proxy, c.HTTP = "", hc
		} else {
			if c.warpHTTP == nil {
				whc, err := httpClient(c.WarpProxy)
				if err != nil {
					return err
				}
				c.warpHTTP = whc
			}
			c.Impersonate = ""
			c.Proxy, c.HTTP = c.WarpProxy, c.warpHTTP
		}
		if old != nil && old != c.HTTP && old != c.warpHTTP {
			old.CloseIdleConnections()
		}
		return nil
	}
	hc, err := httpClient(p)
	if err != nil {
		return err
	}
	if p != "" && c.WarpImpersonate != "" && c.Impersonate == c.WarpImpersonate {
		// The sidecar was only there to carry WARP egress; an
		// explicit proxy must actually apply, and sidecar egress
		// ignores the proxy setting. Clearing the proxy later
		// restores the warp sidecar (above).
		c.Impersonate = ""
	}
	old := c.HTTP
	c.Proxy, c.HTTP = p, hc
	if old != nil && old != hc && old != c.warpHTTP {
		// Reap the replaced transport's pooled connections and
		// their goroutines instead of leaking them per switch.
		// warpHTTP is kept: WARP auto/on may need it again.
		old.CloseIdleConnections()
	}
	return nil
}

func (c *Client) headers(req *http.Request, accept string, jsonBody bool) {
	ua := os.Getenv("CLAUDE_USER_AGENT")
	if ua == "" {
		ua = DefaultUA
	}
	major := "154"
	if m := chromeVersionRe.FindStringSubmatch(ua); m != nil {
		major = m[1]
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if jsonBody {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Origin", BaseURL)
	req.Header.Set("Priority", "u=1, i")
	req.Header.Set("Referer", BaseURL+"/new")
	if major == "154" {
		// Exact brand list/GREASE a real Chrome 154 sends.
		req.Header.Set("Sec-CH-UA", `"Chromium";v="154", "Google Chrome";v="154", "Not A(Brand";v="99"`)
	} else {
		req.Header.Set("Sec-CH-UA", fmt.Sprintf(`"Chromium";v="%s", "Google Chrome";v="%s", "Not_A Brand";v="24"`, major, major))
	}
	req.Header.Set("Sec-CH-UA-Mobile", "?0")
	req.Header.Set("Sec-CH-UA-Platform", `"Windows"`)
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Cookie", c.Cookie)
}

// nonStreamTimeout bounds a whole non-streaming request
// (headers + body) when the caller gave ctx no deadline. Without
// it, a body that stalls after the headers hangs /usage, /models
// and friends forever on context.Background() callers (C-12). An
// explicit caller deadline is respected as-is. A var so tests can
// shrink it. Streaming (Stream) uses an idle timeout instead: a
// long reply is fine as long as bytes keep arriving.
var nonStreamTimeout = 60 * time.Second

// streamIdleTimeout bounds silence on a streaming response: no
// bytes for this long (before headers or between events) aborts
// the stream instead of hanging forever (C-12). Generous because
// long thinking pauses are legitimate; Claude's own pings reset
// it in practice. A var so tests can shrink it.
var streamIdleTimeout = 120 * time.Second

func nonStreamCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, nonStreamTimeout)
}

// cancelBody ties a derived ctx's cancel to body Close. Close
// runs before cancel so the transport can still slurp a small
// unread remainder and return the connection to the pool.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
	once   sync.Once
}

func (b *cancelBody) Close() error {
	var err error
	b.once.Do(func() {
		err = b.ReadCloser.Close()
		b.cancel()
	})
	return err
}

// do is the non-streaming path: every caller reads a bounded
// JSON/HTML body, so the whole exchange gets a deadline. Stream
// bypasses do (it calls doRaw) and is idle-bounded instead.
func (c *Client) do(ctx context.Context, method, path, accept string, payload any) (*http.Response, error) {
	var payloadBytes []byte
	if payload != nil {
		payloadBytes, _ = json.Marshal(payload)
	}
	ctx, cancel := nonStreamCtx(ctx)
	resp, err := c.doRaw(ctx, method, path, accept, payloadBytes, nil, false)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// doRaw sends pre-marshaled bytes; gzipBody compresses them like
// the browser, extra adds browser client headers.
func (c *Client) doRaw(ctx context.Context, method, path, accept string, payloadBytes []byte, extra map[string]string, gzipBody bool) (*http.Response, error) {
	resp, err := c.doAttempt(ctx, method, path, accept, payloadBytes, extra, gzipBody, false)
	if err != nil && c.WarpMode == WarpAuto && c.Proxy == "" && ctx.Err() == nil && IsCloudflareBlock(err) {
		// Auto mode: a Cloudflare block (only that) is retried
		// once through WARP. The blocked request never reached
		// the app, so the retry cannot duplicate a message.
		return c.doAttempt(ctx, method, path, accept, payloadBytes, extra, gzipBody, true)
	}
	return resp, err
}

func (c *Client) doAttempt(ctx context.Context, method, path, accept string, payloadBytes []byte, extra map[string]string, gzipBody bool, viaWarp bool) (*http.Response, error) {
	payload := payloadBytes
	var resp *http.Response
	var err error
	impersonate := c.Impersonate
	hc := c.HTTP
	effProxy := c.Proxy
	if viaWarp {
		impersonate = c.WarpImpersonate
		effProxy = c.WarpProxy
		c.warpMu.Lock()
		hc = c.warpHTTP
		if hc == nil {
			hc, err = httpClient(c.WarpProxy)
			if err == nil {
				c.warpHTTP = hc
			}
		}
		c.warpMu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	if impersonate != "" {
		// Route through the localhost curl_cffi sidecar. The proxy
		// setting does not apply here; the sidecar does the egress
		// (it accepts its own upstream proxy via IMPERSONATE_PROXY).
		probe, perr := http.NewRequestWithContext(ctx, method, c.Base+path, nil)
		if perr != nil {
			return nil, perr
		}
		c.headers(probe, accept, payload != nil)
		for k, v := range extra {
			probe.Header.Set(k, v)
		}
		body := payloadBytes
		if gzipBody && len(body) > 0 {
			body = gzipBytes(body)
			probe.Header.Set("Content-Encoding", "gzip")
		}
		resp, err = c.doViaSidecarURL(ctx, method, c.Base+path, probe.Header, body, impersonate)
		if err != nil {
			if viaWarp || (c.WarpMode == WarpOn && impersonate == c.WarpImpersonate && impersonate != "") {
				// The warp-routed sidecar failed: most often its
				// upstream WARP proxy is not running. Say that
				// plainly instead of a generic sidecar error.
				return nil, WarpUnreachableError(c.WarpProxy)
			}
			return nil, err
		}
	} else {
		var body io.Reader
		sendBytes := payloadBytes
		if gzipBody && len(sendBytes) > 0 {
			sendBytes = gzipBytes(sendBytes)
		}
		if payload != nil {
			body = bytes.NewReader(sendBytes)
		}
		req, rerr := http.NewRequestWithContext(ctx, method, c.Base+path, body)
		if rerr != nil {
			return nil, rerr
		}
		c.headers(req, accept, payload != nil)
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		if gzipBody && len(payloadBytes) > 0 {
			req.Header.Set("Content-Encoding", "gzip")
		}
		resp, err = hc.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				// Client disconnect or upstream timeout: surface it
				// as-is so callers stop instead of retrying.
				return nil, ctx.Err()
			}
			if effProxy != "" {
				if viaWarp || (c.WarpMode == WarpOn && effProxy == c.WarpProxy) {
					return nil, WarpUnreachableError(effProxy)
				}
				return nil, &Error{Msg: "Proxy unreachable: " + MaskProxy(effProxy) + ". Check the proxy app/address, or turn it off with /proxy off."}
			}
			return nil, &Error{Msg: "Network error. Check your connection and try again."}
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 65536))
		resp.Body.Close()
		s := string(b)
		cf := strings.Contains(s, "Just a moment") || strings.Contains(s, "challenge-platform") || strings.Contains(s, "cf-chl")
		authInvalid := resp.StatusCode == 401 || AuthInvalidEvidence(s)
		retry := resp.Header.Get("Retry-After")
		return nil, &Error{Msg: diagnose(resp.StatusCode, cf, retry, authInvalid), Status: resp.StatusCode, RetryAfter: retry, CF: cf, AuthInvalid: authInvalid, RateHeaders: RateLimitHeaders(resp.Header)}
	}
	return resp, nil
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	ctx, cancel := nonStreamCtx(ctx)
	defer cancel()
	resp, err := c.do(ctx, "GET", path, "application/json", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}
func (c *Client) postJSON(ctx context.Context, path string, payload any, out any) error {
	ctx, cancel := nonStreamCtx(ctx)
	defer cancel()
	resp, err := c.do(ctx, "POST", path, "application/json", payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

type Org struct {
	UUID         string   `json:"uuid"`
	Capabilities []string `json:"capabilities"`
	RateLimit    string   `json:"rate_limit_tier"`
	Plan         string   `json:"plan"`
}

func (c *Client) Organizations(ctx context.Context) ([]Org, error) {
	var orgs []Org
	err := c.getJSON(ctx, "/api/organizations", &orgs)
	return orgs, err
}
func (c *Client) OrgUUID(ctx context.Context) (string, error) {
	orgs, err := c.Organizations(ctx)
	if err != nil {
		return "", err
	}
	for _, o := range orgs {
		for _, cap := range o.Capabilities {
			if cap == "chat" {
				return o.UUID, nil
			}
		}
	}
	if len(orgs) > 0 {
		return orgs[0].UUID, nil
	}
	return "", &Error{Msg: "No account found for this cookie."}
}

type ConvSummary struct {
	UUID      string `json:"uuid"`
	Name      string `json:"name"`
	UpdatedAt string `json:"updated_at"`
	Model     string `json:"model"`
}

// ListConversations pages through the conversation list, capped
// at 20 pages (1000 conversations) so a huge account cannot hang
// /list. truncated reports that the cap was hit while the server
// still had more, so the caller can say so instead of silently
// showing a partial list as complete (C-36).
func (c *Client) ListConversations(ctx context.Context, org string) (out []ConvSummary, truncated bool, err error) {
	cursor := ""
	for page := 0; page < 20; page++ {
		path := "/api/organizations/" + url.PathEscape(org) + "/chat_conversations_v2?limit=50"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var data struct {
			Data    []ConvSummary `json:"data"`
			HasMore bool          `json:"has_more"`
			Cursor  string        `json:"cursor"`
		}
		if err := c.getJSON(ctx, path, &data); err != nil {
			return out, false, err
		}
		out = append(out, data.Data...)
		if !data.HasMore || data.Cursor == "" {
			return out, false, nil
		}
		cursor = data.Cursor
	}
	return out, true, nil
}

type Message struct {
	Sender string
	Text   string
}

func (c *Client) GetConversation(ctx context.Context, org, conv string) ([]Message, string, error) {
	var data struct {
		Name     string `json:"name"`
		Messages []struct {
			Sender  string `json:"sender"`
			Text    string `json:"text"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"chat_messages"`
	}
	path := "/api/organizations/" + url.PathEscape(org) + "/chat_conversations/" + url.PathEscape(conv)
	if err := c.getJSON(ctx, path, &data); err != nil {
		return nil, "", err
	}
	var msgs []Message
	for _, m := range data.Messages {
		text := m.Text
		if text == "" {
			for _, b := range m.Content {
				if b.Type == "text" {
					text += b.Text
				}
			}
		}
		if text != "" {
			msgs = append(msgs, Message{Sender: m.Sender, Text: text})
		}
	}
	return msgs, data.Name, nil
}

func (c *Client) CreateConversation(ctx context.Context, org, model string) (string, error) {
	id := UUID()
	payload := map[string]any{"uuid": id, "name": "", "is_temporary": false}
	if model != "" {
		payload["model"] = model
	}
	var out struct {
		UUID string `json:"uuid"`
	}
	err := c.postJSON(ctx, "/api/organizations/"+url.PathEscape(org)+"/chat_conversations", payload, &out)
	if err != nil {
		// Return the client-generated id even on failure: the
		// conversation may exist server-side (e.g. created, then
		// rate limited), and the caller can reuse it instead of
		// leaving an orphan chat behind.
		return id, err
	}
	if out.UUID != "" {
		return out.UUID, nil
	}
	return id, nil
}

type UsageWindow struct {
	Name     string
	Percent  float64
	ResetsAt string
}

func ParseUsage(data map[string]any) []UsageWindow {
	type raw struct {
		name  string
		u     float64
		reset string
	}
	var raws []raw
	for name, v := range data {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		u, ok := m["utilization"].(float64)
		if !ok {
			continue
		}
		reset, _ := m["resets_at"].(string)
		if reset == "" {
			reset, _ = m["reset_at"].(string)
		}
		raws = append(raws, raw{name, u, reset})
	}
	// /usage sends percent 0..100; 1.0 is 1%, never 100% (C-07).
	var out []UsageWindow
	for _, r := range raws {
		pct := r.u
		if pct < 0 {
			pct = 0
		}
		out = append(out, UsageWindow{Name: r.name, Percent: pct, ResetsAt: r.reset})
	}
	// stable order: five_hour, seven_day, rest
	rank := func(n string) int {
		switch n {
		case "five_hour":
			return 0
		case "seven_day":
			return 1
		}
		return 2
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if rank(out[j].Name) < rank(out[i].Name) || (rank(out[j].Name) == rank(out[i].Name) && out[j].Name < out[i].Name) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}
func (c *Client) Usage(ctx context.Context, org string) ([]UsageWindow, error) {
	var data map[string]any
	err := c.getJSON(ctx, "/api/organizations/"+url.PathEscape(org)+"/usage", &data)
	if err != nil {
		return nil, err
	}
	return ParseUsage(data), nil
}

// SSE
type Event struct {
	Type string
	Data map[string]any
}

func (e Event) delta() map[string]any {
	d, _ := e.Data["delta"].(map[string]any)
	return d
}
func (e Event) TextDelta() string {
	d := e.delta()
	if d != nil && d["type"] == "text_delta" {
		s, _ := d["text"].(string)
		return s
	}
	return ""
}
func (e Event) ThinkingDelta() string {
	d := e.delta()
	if d != nil && d["type"] == "thinking_delta" {
		if s, ok := d["thinking"].(string); ok {
			return s
		}
		s, _ := d["text"].(string)
		return s
	}
	return ""
}
func (e Event) SummaryDelta() string {
	d := e.delta()
	if d != nil && (d["type"] == "thinking_summary_delta" || d["type"] == "thinking_delta") {
		for _, k := range []string{"summary", "thinking", "text"} {
			if s, ok := d[k].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

// maxSSELineBytes caps one SSE line. It is far above any real
// delta (the old bufio.Scanner cap of 1 MiB aborted the whole
// stream on a large tool result, C-16) but still bounds memory
// against a broken upstream sending an endless line. A var so
// tests can shrink it.
var maxSSELineBytes = 64 << 20

func ScanSSE(r io.Reader, fn func(Event)) error {
	br := bufio.NewReaderSize(r, 65536)
	eventType := ""
	var parts []string
	flush := func() {
		if len(parts) == 0 {
			return
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(strings.Join(parts, "\n")), &data); err != nil {
			data = map[string]any{"raw": strings.Join(parts, "\n")}
		}
		t := eventType
		if t == "" {
			t, _ = data["type"].(string)
		}
		fn(Event{Type: t, Data: data})
		parts = nil
		eventType = ""
	}
	for {
		line, err := readSSELine(br)
		if line != "" || err == nil {
			line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			switch {
			case line == "":
				flush()
			case strings.HasPrefix(line, "event:"):
				eventType = strings.TrimSpace(line[6:])
			case strings.HasPrefix(line, "data:"):
				parts = append(parts, strings.TrimSpace(line[5:]))
			}
		}
		if err != nil {
			flush()
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// readSSELine reads one \n-terminated line of any length up to
// maxSSELineBytes, returning the line (with terminator) plus
// io.EOF when the stream ends, possibly mid-line.
func readSSELine(br *bufio.Reader) (string, error) {
	var sb strings.Builder
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			if sb.Len()+len(frag) > maxSSELineBytes {
				return "", &Error{Msg: "Claude stream sent an oversized event; the reply was cut. Try again."}
			}
			sb.Write(frag)
		}
		switch err {
		case nil:
			return sb.String(), nil
		case bufio.ErrBufferFull:
			continue
		default: // io.EOF or a read error, with any partial line
			return sb.String(), err
		}
	}
}

// idleWatch cancels a stream ctx after a period with no bytes.
// reset() is called on every chunk read (and once headers
// arrive); fired reports whether the watch, not the caller,
// ended the stream, so the error can say "stalled" plainly.
type idleWatch struct {
	mu      sync.Mutex
	timer   *time.Timer
	gen     int
	fired   bool
	stopped bool
	timeout time.Duration
	cancel  context.CancelFunc
}

func newIdleWatch(timeout time.Duration, cancel context.CancelFunc) *idleWatch {
	w := &idleWatch{timeout: timeout, cancel: cancel}
	w.mu.Lock()
	w.scheduleLocked()
	w.mu.Unlock()
	return w
}

func (w *idleWatch) scheduleLocked() {
	w.gen++
	gen := w.gen
	w.timer = time.AfterFunc(w.timeout, func() {
		w.mu.Lock()
		if w.stopped || gen != w.gen {
			w.mu.Unlock()
			return
		}
		w.fired = true
		w.mu.Unlock()
		w.cancel()
	})
}

func (w *idleWatch) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.fired {
		return
	}
	w.timer.Stop()
	w.scheduleLocked()
}

func (w *idleWatch) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	w.timer.Stop()
}

func (w *idleWatch) hasFired() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fired
}

type idleReader struct {
	r io.Reader
	w *idleWatch
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.w.reset()
	}
	return n, err
}

type SendOptions struct {
	Model, Effort, Parent string
	// HumanUUID/AssistantUUID are the client-generated turn
	// message uuids (browser shape). AssistantUUID becomes
	// the next follow-up's parent_message_uuid.
	HumanUUID, AssistantUUID string
	// NewConversation adds create_conversation_params (inline
	// creation, browser shape for a first message).
	NewConversation bool
	// ProjectUUID creates the new conversation inside this
	// Claude Project, inheriting its knowledge/instructions.
	ProjectUUID string
}

func (c *Client) Stream(ctx context.Context, org, conv, prompt string, opts SendOptions, fn func(Event)) error {
	payload := completionPayload(prompt, opts, opts.NewConversation)
	sha, build := c.clientBuild(ctx)
	referer := BaseURL + "/new"
	if !opts.NewConversation && conv != "" {
		referer = BaseURL + "/chat/" + conv
	}
	extra := map[string]string{
		"Referer":                       referer,
		"Anthropic-Client-Sha":          sha,
		"Anthropic-Client-Build":        build,
		"Anthropic-Client-Platform":     "web_claude_ai",
		"Anthropic-Client-Capabilities": clientCapabilities,
		"Anthropic-Device-Id":           deviceID(),
	}
	path := "/api/organizations/" + url.PathEscape(org) + "/chat_conversations/" + url.PathEscape(conv) + "/completion"
	// Idle-bounded, not total-bounded: silence before the headers
	// or between events for streamIdleTimeout aborts the stream
	// (C-12); a long reply with bytes flowing is untouched. The
	// watch starts before the request so a sidecar/upstream that
	// never sends headers is covered too.
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	watch := newIdleWatch(streamIdleTimeout, cancel)
	defer watch.stop()
	resp, err := c.doRaw(ctx, "POST", path, "text/event-stream", payload, extra, true)
	if err != nil {
		if watch.hasFired() && parent.Err() == nil {
			return &Error{Msg: "Claude stream stalled (no data). Try again."}
		}
		if parent.Err() != nil {
			return parent.Err()
		}
		return err
	}
	defer resp.Body.Close()
	watch.reset()
	if err := ScanSSE(&idleReader{r: resp.Body, w: watch}, fn); err != nil {
		if watch.hasFired() && parent.Err() == nil {
			return &Error{Msg: "Claude stream stalled (no data). Try again."}
		}
		if parent.Err() != nil {
			return parent.Err()
		}
		return err
	}
	return nil
}
