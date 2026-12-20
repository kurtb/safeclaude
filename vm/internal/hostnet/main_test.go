package hostnet

import (
	"strings"
	"testing"
)

func TestFirewallPolicy(t *testing.T) {
	n := network{Interface: "devvmbr0", Subnet: "10.63.0.0/24", ProxyIP: "10.63.0.1"}
	links := []link{
		{Name: "dvmp-1234abcd", Addresses: []address{{Family: "inet", Local: "192.0.2.65", Bits: 27, Scope: "global"}}},
		{Name: "other", Addresses: []address{{Family: "inet", Local: "192.0.2.30", Bits: 24, Scope: "global"}}},
		{Name: "dvmp-22222222", Addresses: []address{{Family: "inet", Local: "169.254.1.1", Bits: 16, Scope: "link"}}},
	}
	rules, err := renderFirewall(n, links)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"add table inet devvm\ndelete table inet devvm\ntable inet devvm",
		"add table bridge devvm\ndelete table bridge devvm\ntable bridge devvm",
		`iifname "devvmbr0" ip saddr 10.63.0.0/24 return`,
		`iifname "dvmp-1234abcd" ip saddr 192.0.2.65/27 return`,
		`iifname "dvmp-1234abcd" ip daddr 192.0.2.65 udp dport 53 accept`,
		`iifname "dvmp-1234abcd" ip daddr 192.0.2.65 tcp dport 53 accept`,
		"ip daddr 192.0.2.65 meta l4proto { tcp, udp } th dport 53 counter drop",
		`iifname "dvmp-*" tcp dport 443 dnat ip to 10.63.0.1:3130`,
		`iifname "dvmp-*" counter reject`,
	} {
		if !strings.Contains(string(rules), want) {
			t.Errorf("missing policy rule %q", want)
		}
	}
	for _, addr := range []string{"192.0.2.30", "169.254.1.1"} {
		if strings.Contains(string(rules), addr) {
			t.Errorf("unexpected DNS gateway %s", addr)
		}
	}
}

func TestProxyAction(t *testing.T) {
	previous := proxyFiles{[]byte("config"), []byte("a.test\nb.test\n"), []byte("bogons")}
	for _, tt := range []struct {
		name, config, domains, bogons, want string
	}{
		{"unchanged", "config", "a.test\nb.test\n", "bogons", ""},
		{"added name", "config", "a.test\nb.test\nc.test\n", "bogons", "reload"},
		{"removed name", "config", "a.test\n", "bogons", "restart"},
		{"replaced name", "config", "b.test\nc.test\n", "bogons", "restart"},
		{"changed config", "new", "a.test\nb.test\n", "bogons", "restart"},
		{"changed bogons", "config", "a.test\nb.test\n", "new", "reload"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			candidate := proxyFiles{[]byte(tt.config), []byte(tt.domains), []byte(tt.bogons)}
			if got := proxyAction(previous, candidate); got != tt.want {
				t.Errorf("proxyAction = %q, want %q", got, tt.want)
			}
		})
	}
	t.Run("missing applied list", func(t *testing.T) {
		if got := proxyAction(proxyFiles{config: previous.config}, previous); got != "restart" {
			t.Errorf("proxyAction = %q, want restart", got)
		}
	})
}

func TestBogonsIncludeAllLocalIPv4Addresses(t *testing.T) {
	links := []link{
		{Name: "lo", Addresses: []address{{Family: "inet", Local: "127.0.0.1", Scope: "host"}}},
		{Name: "eth0", Addresses: []address{
			{Family: "inet", Local: "192.0.2.90"}, {Family: "inet", Local: "10.0.0.1"},
		}},
		{Name: "eth1", Addresses: []address{
			{Family: "inet", Local: "10.0.0.1"}, {Family: "inet6", Local: "::1"},
		}},
	}
	got, err := renderBogons([]byte("127.0.0.0/8\n"), links)
	if err != nil {
		t.Fatal(err)
	}
	want := "127.0.0.0/8\n# this host's own addresses, at apply time\n10.0.0.1/32\n127.0.0.1/32\n192.0.2.90/32\n"
	if string(got) != want {
		t.Errorf("bogons = %q, want %q", got, want)
	}
}
