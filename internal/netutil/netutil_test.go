package netutil

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNameserversReadsPrefixResolvConf(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	conf := "# termux\nnameserver 8.8.8.8\nnameserver 8.8.4.4\nnameserver bogus\n"
	if err := os.WriteFile(filepath.Join(dir, "etc", "resolv.conf"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PREFIX", dir)
	got := Nameservers()
	if len(got) < 2 || got[0] != "8.8.8.8" || got[1] != "8.8.4.4" {
		t.Fatalf("nameservers = %v", got)
	}
	for _, s := range got {
		if net.ParseIP(s) == nil {
			t.Fatalf("invalid nameserver %q in %v", s, got)
		}
	}
}

func TestDialContextIPLiteral(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, _ := ln.Accept()
		if c != nil {
			c.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}
