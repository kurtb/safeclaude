package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeHost(t *testing.T) {
	for _, tt := range []struct {
		input, host   string
		legacy, valid bool
	}{
		{"HTTPS://EXAMPLE.COM./some/path", "example.com", false, true},
		{"cidr:EXAMPLE.COM", "example.com", true, true},
		{"xn--bcher-kva.example", "xn--bcher-kva.example", false, true},
		{"*.example.com", "*.example.com", false, false},
		{"example.com:443", "example.com:443", false, false},
		{"192.0.2.1", "192.0.2.1", false, false},
		{"example.com.", "example.com", false, true},
		{"example.com..", "example.com.", false, false},
		{"localhost", "localhost", false, false},
		{"K.example", "K.example", false, false},
		{"example." + strings.Repeat("a", 64), "example." + strings.Repeat("a", 64), false, false},
	} {
		t.Run(tt.input, func(t *testing.T) {
			host, legacy, valid := normalizeHost(tt.input)
			if host != tt.host || legacy != tt.legacy || valid != tt.valid {
				t.Errorf("normalizeHost(%q) = (%q, %t, %t), want (%q, %t, %t)", tt.input, host, legacy, valid, tt.host, tt.legacy, tt.valid)
			}
		})
	}
}

func TestAllowedInRequiresAnExactLine(t *testing.T) {
	file := filepath.Join(t.TempDir(), "allowlist.local")
	if err := os.WriteFile(file, []byte("cidr:old.example\nsub.example.com\n# comment.example\nexact.example"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		host string
		want bool
	}{
		{"old.example", true},
		{"exact.example", true},
		{"example.com", false},
		{"comment.example", false},
	} {
		if got := allowedIn(file, tt.host); got != tt.want {
			t.Errorf("allowedIn(..., %q) = %t, want %t", tt.host, got, tt.want)
		}
	}
}

func TestPrintAllowlistUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a mode-000 file")
	}
	file := filepath.Join(t.TempDir(), "allowlist.local")
	if err := os.WriteFile(file, []byte("extra.example\n"), 0000); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(t.TempDir(), "allowlist.conf")
	writeFile(t, base, "base.example\n", 0o644)
	if status := printAllowlist(file, base); status != 2 {
		t.Errorf("printAllowlist on unreadable file = %d, want 2", status)
	}
}
