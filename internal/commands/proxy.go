package commands

import (
	"fmt"
	"strings"

	"claude/internal/transport"
)

// ProxyCommand is the one place the global proxy is set:
//
//	claude proxy                          show the global proxy
//	claude proxy socks5h://host:port      set it for ALL accounts
//	claude proxy off                      clear it for all accounts
//	claude proxy --account NAME <url>     override for one account
//	claude proxy --account NAME off       that account goes direct
//	claude proxy --account NAME clear     drop override, use global
//
// Setup never asks for a proxy; every account uses the global
// one unless it has its own override.
func ProxyCommand(args []string, account string) error {
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--account" && i+1 < len(args):
			i++
			account = args[i]
		case strings.HasPrefix(args[i], "--account="):
			account = strings.TrimPrefix(args[i], "--account=")
		default:
			rest = append(rest, args[i])
		}
	}
	if len(rest) > 1 {
		return fmt.Errorf("usage: claude proxy [<url>|off] [--account NAME [<url>|off|clear]]")
	}
	if len(rest) == 0 {
		fmt.Println("Global proxy:", transport.ProxyStatus())
		if account != "" {
			if v := transport.AccountProxy(account); v != "" {
				fmt.Printf("Account %s override: %s\n", disp(account), disp(proxyLabel(v)))
			} else {
				fmt.Printf("Account %s: uses the global proxy\n", disp(account))
			}
		}
		fmt.Println("Set for all accounts: claude proxy socks5h://host:port")
		fmt.Println("One account only:     claude proxy --account NAME socks5h://host:port")
		return nil
	}
	value := strings.TrimSpace(rest[0])
	if account != "" {
		if value == "clear" {
			value = ""
		}
		if err := transport.SaveAccountProxy(account, value); err != nil {
			return err
		}
		if value == "" {
			fmt.Printf("Account %s override cleared; it uses the global proxy.\n", disp(account))
		} else {
			fmt.Printf("Account %s proxy: %s\n", disp(account), disp(proxyLabel(value)))
		}
		return nil
	}
	if value == "clear" {
		value = "off"
	}
	if value != "off" && !transport.ValidProxy(value) {
		return fmt.Errorf("bad proxy address. Use socks5h://127.0.0.1:1080 or http://host:port")
	}
	if err := transport.SaveProxy(value); err != nil {
		return err
	}
	fmt.Println("Global proxy:", transport.ProxyStatus())
	return nil
}

func proxyLabel(v string) string {
	if v == "off" || v == "none" {
		return "off (direct)"
	}
	return transport.MaskProxy(v)
}
