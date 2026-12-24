package gateway

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	accountmeta "claude/internal/accounts"
	"claude/internal/config"
	"claude/internal/render"
	"claude/internal/term"
	"claude/internal/transport"
)

// Serve starts the local API gateway. It binds localhost by default
// and always requires the local API key, so other apps or devices on
// the network cannot spend the pooled accounts.
func Serve(host, port, apiKey, proxy string) error {
	if host == "" {
		host = "127.0.0.1"
	}
	if port == "" {
		port = "8787"
	}
	allowRemote := AllowRemoteFromEnv()
	if err := ValidateBindHost(host, allowRemote); err != nil {
		return err
	}
	created := false
	if apiKey == "" {
		var err error
		apiKey, created, err = LoadOrCreateKey()
		if err != nil {
			return err
		}
	}
	accounts := transport.ListAccounts()
	if len(accounts) == 0 {
		return fmt.Errorf("no accounts saved; run setup first: %s setup", os.Args[0])
	}
	addr := net.JoinHostPort(host, port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	color := os.Getenv("NO_COLOR") == "" && term.IsTTY(os.Stdout)
	p := render.PaletteFor(config.Get("style"), color)
	keyNote := "saved in ~/.claude_api_key"
	if created {
		keyNote = "new key, saved in ~/.claude_api_key"
	}
	gw := New(apiKey, proxy)
	gw.BindHost = host
	gw.AllowRemote = allowRemote
	accountRows := make([][2]string, 0, len(accounts))
	for _, name := range accounts {
		label := accountmeta.EmailOf(name)
		if label == "" {
			label = name
		}
		accountRows = append(accountRows, [2]string{"Account", label})
	}
	rows := [][2]string{
		{"Address", "http://" + addr},
		{"OpenAI API", "http://" + addr + "/v1"},
		{"Anthropic API", "http://" + addr},
		{"Accounts", fmt.Sprintf("%d in pool", len(accounts))},
		{"API key", render.MaskSecret(apiKey) + " (" + keyNote + ")"},
		{"Sessions", "affinity, delta, parallel sessions"},
		{"Health", "http://" + addr + "/health (deep: sidecar + account health)"},
		{"Check", "GET /v1/accounts (auth)"},
	}
	rows = append(rows, accountRows...)
	if imp := gw.impersonateURL(); imp != "" {
		rows = append(rows, [2]string{"Sidecar", imp + " (auto, health-checked)"})
	} else {
		rows = append(rows, [2]string{"Sidecar", "off (direct; enable: pip install 'curl_cffi==0.13.0')"})
	}
	rows = append(rows, [2]string{"WARP", transport.WarpStatus()})
	model := config.Get("model")
	if model == "" && len(accounts) > 0 {
		model = config.Get("health_default_model_" + accounts[0])
	}
	if model == "" {
		model = "default (auto)"
	} else if config.Get("model") == "" {
		model += " (default)"
	}
	rows = append(rows, [2]string{"Model", model})
	if d := gw.upstreamTimeout(); d > 0 {
		rows = append(rows, [2]string{"Timeout", d.String() + " per completion"})
	}
	if lp := gw.logPath(); lp != "" {
		rows = append(rows, [2]string{"Log", os.Args[0] + " logs (structured, rotated)"})
	}
	if officialFallbackEnabled() {
		rows = append(rows, [2]string{"Fallback", "official API on (billed separately)"})
	}
	for _, l := range render.Banner("Claude pool API", "Your accounts, as a model for other agents.", p, color, render.Width()) {
		fmt.Println(l)
	}
	for _, l := range render.Panel(rows, p, color, render.Width()) {
		fmt.Println(l)
	}
	fmt.Println("  Listening. Ctrl+C to stop. Point your agent at the OpenAI API above.")
	if !IsLoopbackHost(host) {
		fmt.Println("  Warning: bound beyond localhost over plain HTTP (--allow-remote). The API key and all prompts/replies travel unencrypted and can be sniffed; anyone with the key can use your accounts. Use a TLS reverse proxy or SSH tunnel, and set CLAUDE_ALLOWED_HOSTS to your proxy hostname to keep the Host check strict.")
	}
	// Keep the model catalog fresh from Claude itself so a newly
	// released model appears without a restart or code change.
	// Each refresh is bounded so a hung upstream cannot pile up.
	go func() {
		refresh := func() {
			per := gw.shortTimeout()
			if per <= 0 {
				per = defaultShortTimeout
			}
			ctx, cancel := context.WithTimeout(context.Background(),
				per*time.Duration(len(accounts)+1))
			defer cancel()
			gw.catalog(ctx, true)
		}
		refresh()
		ticker := time.NewTicker(modelsTTL())
		defer ticker.Stop()
		for range ticker.C {
			refresh()
		}
	}()
	// Periodic read-only account health checks (default 15m):
	// a dead cookie is benched before a completion fails on it,
	// and readmitted automatically when valid again.
	gw.startAccountHealthLoop()
	gw.logEvent(nil, "startup",
		"address", addr,
		"accounts", len(accounts),
		"sidecar", gw.impersonateURL(),
		"warp", transport.WarpStatus(),
		"log_file", gw.logPath(),
	)
	srv := &http.Server{
		Handler:           gw.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: streaming completions may run up to
		// the upstream timeout.
	}
	return srv.Serve(ln)
}
