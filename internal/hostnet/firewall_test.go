package hostnet

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNetworkFromEnv(t *testing.T) {
	for _, tt := range []struct {
		name               string
		net, subnet, proxy string
		want               network
		wantErr            string
	}{
		{name: "defaults", want: network{"devvmbr0", "10.63.0.0/24", "10.63.0.1"}},
		{
			name: "overrides", net: "br-test.1_a", subnet: "192.0.2.0/27", proxy: "192.0.2.1",
			want: network{"br-test.1_a", "192.0.2.0/27", "192.0.2.1"},
		},
		{name: "longest interface name", net: "abcdefghijklmno", want: network{"abcdefghijklmno", "10.63.0.0/24", "10.63.0.1"}},
		{name: "interface name too long", net: "abcdefghijklmnop", wantErr: "DEVVM_NET must be a bridge name"},
		{name: "interface with a space", net: "br 0", wantErr: "DEVVM_NET must be a bridge name"},
		{name: "interface closing the quote", net: `br0" accept`, wantErr: "DEVVM_NET must be a bridge name"},
		{name: "interface with a newline", net: "br0\n", wantErr: "DEVVM_NET must be a bridge name"},
		{name: "interface wildcard", net: "br*", wantErr: "DEVVM_NET must be a bridge name"},
		{name: "IPv6 subnet", subnet: "fd00::/64", wantErr: "DEVVM_SUBNET must be an IPv4 prefix"},
		{name: "subnet without a length", subnet: "10.63.0.0", wantErr: "DEVVM_SUBNET must be an IPv4 prefix"},
		{name: "subnet length out of range", subnet: "10.63.0.0/33", wantErr: "DEVVM_SUBNET must be an IPv4 prefix"},
		{name: "subnet with trailing rule", subnet: "10.63.0.0/24 accept", wantErr: "DEVVM_SUBNET must be an IPv4 prefix"},
		{name: "IPv4-mapped subnet", subnet: "::ffff:10.63.0.0/120", wantErr: "DEVVM_SUBNET must be an IPv4 prefix"},
		{name: "IPv6 proxy address", proxy: "fd00::1", wantErr: "DEVVM_PROXY_IP must be an IPv4 address"},
		{name: "proxy host name", proxy: "proxy.example", wantErr: "DEVVM_PROXY_IP must be an IPv4 address"},
		{name: "proxy address with a port", proxy: "10.63.0.1:3129", wantErr: "DEVVM_PROXY_IP must be an IPv4 address"},
		{name: "proxy prefix", proxy: "10.63.0.1/24", wantErr: "DEVVM_PROXY_IP must be an IPv4 address"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DEVVM_NET", tt.net)
			t.Setenv("DEVVM_SUBNET", tt.subnet)
			t.Setenv("DEVVM_PROXY_IP", tt.proxy)
			got, err := networkFromEnv()
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("networkFromEnv() error = %v, want %q", err, tt.wantErr)
				}
				if got != (network{}) {
					t.Errorf("networkFromEnv() = %+v with an error, want the zero network", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("networkFromEnv() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRenderFirewallBridgeAddresses(t *testing.T) {
	n := network{Interface: "devvmbr0", Subnet: "10.63.0.0/24", ProxyIP: "10.63.0.1"}
	for _, tt := range []struct {
		name    string
		link    link
		wantErr string
		want    string // rule the policy must hold when there is no error
	}{
		{
			name: "host route", link: link{"dvmp-1234abcd", []address{{"inet", "192.0.2.1", 32, "global"}}},
			want: `iifname "dvmp-1234abcd" ip saddr 192.0.2.1/32 return`,
		},
		{
			name: "unparsable address", link: link{"dvmp-1234abcd", []address{{"inet", "gateway", 24, "global"}}},
			wantErr: "invalid IPv4 prefix on dvmp-1234abcd",
		},
		{
			name: "IPv6 address in the IPv4 family", link: link{"dvmp-1234abcd", []address{{"inet", "2001:db8::1", 24, "global"}}},
			wantErr: "invalid IPv4 prefix on dvmp-1234abcd",
		},
		{
			name: "prefix too long", link: link{"dvmp-1234abcd", []address{{"inet", "192.0.2.1", 33, "global"}}},
			wantErr: "invalid IPv4 prefix on dvmp-1234abcd",
		},
		{
			name: "negative prefix", link: link{"dvmp-1234abcd", []address{{"inet", "192.0.2.1", -1, "global"}}},
			wantErr: "invalid IPv4 prefix on dvmp-1234abcd",
		},
		{
			name: "invalid address on an unmanaged bridge is ignored",
			link: link{"dvmp-1234abcdef", []address{{"inet", "gateway", 24, "global"}}},
			want: `iifname "devvmbr0" ip saddr 10.63.0.0/24 return`,
		},
		{
			name: "IPv6 family on a project bridge is ignored",
			link: link{"dvmp-1234abcd", []address{{"inet6", "2001:db8::1", 64, "global"}}},
			want: `iifname "devvmbr0" ip saddr 10.63.0.0/24 return`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rules, err := renderFirewall(n, []link{tt.link})
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("renderFirewall error = %v, want %q", err, tt.wantErr)
				}
				if rules != nil {
					t.Errorf("renderFirewall returned %d bytes of policy with an error", len(rules))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(rules), tt.want) {
				t.Errorf("policy lacks %q", tt.want)
			}
			if strings.Contains(string(rules), "2001:db8::1") || strings.Contains(string(rules), "gateway") {
				t.Error("policy holds an address that should have been ignored")
			}
		})
	}
}

func TestAddresses(t *testing.T) {
	t.Run("parses ip output", func(t *testing.T) {
		r := newRig(t)
		got, err := r.addresses()
		if err != nil {
			t.Fatal(err)
		}
		want := []link{
			{"lo", []address{{"inet", "127.0.0.1", 8, "host"}}},
			{"eth0", []address{{"inet", "192.0.2.90", 24, "global"}}},
			{"dvmp-1234abcd", []address{{"inet", "10.99.0.1", 27, "global"}}},
		}
		if !slices.EqualFunc(got, want, func(a, b link) bool {
			return a.Name == b.Name && slices.Equal(a.Addresses, b.Addresses)
		}) {
			t.Errorf("addresses() = %+v, want %+v", got, want)
		}
		if got, want := r.calls(t, "ip "), []string{"ip -j -4 addr show"}; !slices.Equal(got, want) {
			t.Errorf("ip calls = %q, want %q", got, want)
		}
	})
	t.Run("command failure", func(t *testing.T) {
		r := newRig(t)
		t.Setenv("STUB_IP_FAIL", "1")
		_, err := r.addresses()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !strings.HasPrefix(err.Error(), "read interface addresses: ") {
			t.Errorf("addresses() error = %v, want a wrapped exit status", err)
		}
	})
	t.Run("malformed output", func(t *testing.T) {
		r := newRig(t)
		write(t, filepath.Join(r.state, "addresses.json"), "not json", 0o644)
		if _, err := r.addresses(); err == nil || !strings.HasPrefix(err.Error(), "parse interface addresses: ") {
			t.Errorf("addresses() error = %v, want a parse error", err)
		}
	})
}

// wantFirewallSnapshots checks the readback nft printed for both tables.
func wantFirewallSnapshots(t *testing.T, r *rig) {
	t.Helper()
	for _, family := range []string{"inet", "bridge"} {
		path := filepath.Join(r.runDir, "devvm-firewall-applied", family)
		if got, want := read(t, path), "table "+family+" devvm\n"; got != want {
			t.Errorf("%s snapshot = %q, want %q", family, got, want)
		}
	}
}

func TestFirewallPersistsAcceptedPolicy(t *testing.T) {
	r := newRig(t)
	t.Setenv("DEVVM_NET", "testbr0")
	t.Setenv("DEVVM_SUBNET", "192.0.2.0/27")
	t.Setenv("DEVVM_PROXY_IP", "192.0.2.1")
	if err := r.firewall(false); err != nil {
		t.Fatalf("firewall: %v\n%s", err, r.stderr)
	}
	state := filepath.Join(r.etcDir, "firewall.nft")
	policy := read(t, state)
	for _, want := range []string{
		`iifname "testbr0" ip saddr 192.0.2.0/27 return`,
		`iifname "dvmp-1234abcd" ip saddr 10.99.0.1/27 return`,
		`iifname "dvmp-*" tcp dport 443 dnat ip to 192.0.2.1:3130`,
	} {
		if !strings.Contains(policy, want) {
			t.Errorf("saved policy lacks %q", want)
		}
	}
	if got := read(t, filepath.Join(r.state, "loaded")); got != policy {
		t.Error("the saved policy differs from the one nft loaded")
	}
	if got, want := entries(t, r.etcDir), []string{"firewall.nft"}; !slices.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", r.etcDir, got, want)
	}
	wantFirewallSnapshots(t, r)
}

func TestFirewallKeepsPreviousPolicyWhenRejected(t *testing.T) {
	r := newRig(t)
	state := filepath.Join(r.etcDir, "firewall.nft")
	write(t, state, "previous policy\n", 0o644)
	t.Setenv("STUB_NFT_REJECT", "1")

	err := r.firewall(false)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("firewall error = %v, want nft's exit status 3", err)
	}
	if got := read(t, state); got != "previous policy\n" {
		t.Errorf("saved policy = %q, want the previous one", got)
	}
	if got, want := entries(t, r.etcDir), []string{"firewall.nft"}; !slices.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", r.etcDir, got, want)
	}
	if exists(t, filepath.Join(r.runDir, "devvm-firewall-applied")) {
		t.Error("a rejected policy produced a readback snapshot")
	}
	if got := r.stderr.String(); got != "nft: syntax error\n" {
		t.Errorf("stderr = %q, want nft's diagnostics", got)
	}
}

func TestFirewallRejectedFirstPolicyIsNotSaved(t *testing.T) {
	r := newRig(t)
	t.Setenv("STUB_NFT_REJECT", "1")
	if err := r.firewall(false); err == nil {
		t.Fatal("firewall = nil, want an error")
	}
	if got := entries(t, r.etcDir); len(got) != 0 {
		t.Errorf("%s holds %q, want nothing", r.etcDir, got)
	}
}

func TestFirewallRestore(t *testing.T) {
	t.Run("loads the saved policy", func(t *testing.T) {
		r := newRig(t)
		state := filepath.Join(r.etcDir, "firewall.nft")
		write(t, state, "saved policy\n", 0o644)
		// A restore at boot must not depend on the current environment.
		t.Setenv("DEVVM_NET", "not a bridge")
		t.Setenv("STUB_IP_FAIL", "1")
		if err := r.firewall(true); err != nil {
			t.Fatalf("firewall --restore: %v\n%s", err, r.stderr)
		}
		if got := read(t, filepath.Join(r.state, "loaded")); got != "saved policy\n" {
			t.Errorf("nft loaded %q, want the saved policy", got)
		}
		if got := read(t, state); got != "saved policy\n" {
			t.Errorf("saved policy = %q, want it unchanged", got)
		}
		if got := r.calls(t, "ip "); len(got) != 0 {
			t.Errorf("restore of a saved policy read interface addresses: %q", got)
		}
		wantFirewallSnapshots(t, r)
	})
	t.Run("renders a policy when none is saved", func(t *testing.T) {
		r := newRig(t)
		if err := r.firewall(true); err != nil {
			t.Fatalf("firewall --restore: %v\n%s", err, r.stderr)
		}
		policy := read(t, filepath.Join(r.etcDir, "firewall.nft"))
		if !strings.Contains(policy, `iifname "dvmp-1234abcd" ip saddr 10.99.0.1/27 return`) {
			t.Error("the rendered policy lacks the project bridge")
		}
		if got := read(t, filepath.Join(r.state, "loaded")); got != policy {
			t.Error("the saved policy differs from the one nft loaded")
		}
		wantFirewallSnapshots(t, r)
	})
	t.Run("rejected saved policy", func(t *testing.T) {
		r := newRig(t)
		state := filepath.Join(r.etcDir, "firewall.nft")
		write(t, state, "saved policy\n", 0o644)
		t.Setenv("STUB_NFT_REJECT", "1")
		if err := r.firewall(true); err == nil {
			t.Fatal("firewall --restore = nil, want an error")
		}
		// The restore must not fall back to rendering a different policy.
		if got, want := r.calls(t, ""), []string{"nft -f " + state}; !slices.Equal(got, want) {
			t.Errorf("commands = %q, want %q", got, want)
		}
		if got := read(t, state); got != "saved policy\n" {
			t.Errorf("saved policy = %q, want it unchanged", got)
		}
	})
}

func TestFirewallStopsBeforeLoading(t *testing.T) {
	for _, tt := range []struct {
		name    string
		restore bool
		setup   func(t *testing.T, r *rig)
		wantErr string
	}{
		{
			name:    "world-writable configuration directory",
			setup:   func(t *testing.T, r *rig) { chmod(t, r.etcDir, 0o777) },
			wantErr: "must be root-owned",
		},
		{
			name:    "configuration directory with another owner",
			setup:   func(t *testing.T, r *rig) { r.rootUID++ },
			wantErr: "must be root-owned",
		},
		{
			name: "group-writable saved policy", restore: true,
			setup: func(t *testing.T, r *rig) {
				write(t, filepath.Join(r.etcDir, "firewall.nft"), "flush ruleset\n", 0o664)
			},
			wantErr: "must be root-owned",
		},
		{
			name: "symlinked saved policy", restore: true,
			setup: func(t *testing.T, r *rig) {
				target := filepath.Join(r.state, "planted.nft")
				write(t, target, "flush ruleset\n", 0o644)
				if err := os.Symlink(target, filepath.Join(r.etcDir, "firewall.nft")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "must be root-owned",
		},
		{
			name:    "invalid bridge name",
			setup:   func(t *testing.T, r *rig) { t.Setenv("DEVVM_NET", `br0" accept`) },
			wantErr: "DEVVM_NET must be a bridge name",
		},
		{
			name:    "invalid subnet",
			setup:   func(t *testing.T, r *rig) { t.Setenv("DEVVM_SUBNET", "fd00::/64") },
			wantErr: "DEVVM_SUBNET must be an IPv4 prefix",
		},
		{
			name:    "interface addresses unavailable",
			setup:   func(t *testing.T, r *rig) { t.Setenv("STUB_IP_FAIL", "1") },
			wantErr: "read interface addresses",
		},
		{
			name: "invalid project bridge address",
			setup: func(t *testing.T, r *rig) {
				write(t, filepath.Join(r.state, "addresses.json"),
					`[{"ifname":"dvmp-1234abcd","addr_info":[{"family":"inet","local":"10.99.0.1","prefixlen":40,"scope":"global"}]}]`, 0o644)
			},
			wantErr: "invalid IPv4 prefix on dvmp-1234abcd",
		},
		{
			name: "lock path is a symlink",
			setup: func(t *testing.T, r *rig) {
				if err := os.Symlink(filepath.Join(r.state, "elsewhere"), filepath.Join(r.runDir, "devvm-firewall.lock")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "open lock",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			tt.setup(t, r)
			err := r.firewall(tt.restore)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("firewall error = %v, want one containing %q", err, tt.wantErr)
			}
			if got := r.calls(t, "nft "); len(got) != 0 {
				t.Errorf("nft ran after the refusal: %q", got)
			}
			if exists(t, filepath.Join(r.runDir, "devvm-firewall-applied")) {
				t.Error("a refused run produced a readback snapshot")
			}
		})
	}
}

func TestFirewallReportsFailedReadback(t *testing.T) {
	r := newRig(t)
	t.Setenv("STUB_NFT_LIST_FAIL", "1")
	err := r.firewall(false)
	if err == nil || !strings.HasPrefix(err.Error(), "read back inet firewall table: ") {
		t.Fatalf("firewall error = %v, want a readback error", err)
	}
	// nft accepted this policy, so it is the one a restore must load.
	if got, want := read(t, filepath.Join(r.etcDir, "firewall.nft")), read(t, filepath.Join(r.state, "loaded")); got != want {
		t.Error("the saved policy differs from the one nft loaded")
	}
}

func TestFirewallRefusesUntrustedSnapshotDirectory(t *testing.T) {
	r := newRig(t)
	mkdir(t, filepath.Join(r.runDir, "devvm-firewall-applied"), 0o777)
	if err := r.firewall(false); err == nil || !strings.Contains(err.Error(), "must be root-owned") {
		t.Fatalf("firewall error = %v, want a trust error", err)
	}
	if got := entries(t, filepath.Join(r.runDir, "devvm-firewall-applied")); len(got) != 0 {
		t.Errorf("snapshots written into an untrusted directory: %q", got)
	}
}
