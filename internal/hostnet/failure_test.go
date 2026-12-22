package hostnet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"
	"time"
)

func TestDNSAndProxyUseSameDomains(t *testing.T) {
	r := newRig(t)
	write(t, filepath.Join(r.etcDir, "allowlist.local"), "# note\r\n cidr:A.Example \v\n\tcidr:C.example\f\n", 0o644)
	if got := r.run([]string{"dns", "192.0.2.1"}); got != 0 || r.stderr.Len() != 0 {
		t.Fatalf("dns status %d, stderr %q", got, r.stderr)
	}
	if r.stdout.String() != "no-resolv\nserver=/a.example/192.0.2.1\nserver=/b.example/192.0.2.1\nserver=/c.example/192.0.2.1\n" {
		t.Fatalf("DNS config %q", r.stdout)
	}
	files, err := r.prepareProxyFiles(testNetwork)
	if err != nil || string(files.domains) != "a.example\nb.example\nc.example\n" || strings.Count(r.stderr.String(), "prefixes") != 1 {
		t.Fatalf("proxy names %q, err %v, warning %q", files.domains, err, r.stderr)
	}
}

func TestDNSPolicyDirectories(t *testing.T) {
	r := newRig(t)
	for _, dir := range []string{r.installDir, r.etcDir} {
		chmod(t, dir, 0o775)
		r.stderr.Reset()
		if status := r.run([]string{"dns", "1.1.1.1"}); status != 1 || r.stdout.Len() != 0 || !strings.Contains(r.stderr.String(), dir+" must be root-owned") {
			t.Errorf("status %d, output %q, error %q", status, r.stdout, r.stderr)
		}
		chmod(t, dir, 0o755)
	}
	if err := os.Remove(r.etcDir); err != nil {
		t.Fatal(err)
	}
	r.stderr.Reset()
	if status := r.run([]string{"dns", "1.1.1.1"}); status != 0 || !strings.Contains(r.stdout.String(), "server=/a.example/1.1.1.1") {
		t.Errorf("base-only DNS status %d, output %q, error %q", status, r.stdout, r.stderr)
	}
	if _, err := os.Stat(r.etcDir); !os.IsNotExist(err) {
		t.Errorf("rendering created local policy directory: %v", err)
	}
}

func TestDNSRefusesIncompletePolicy(t *testing.T) {
	for _, tt := range []struct{ name, upstream, data, want string }{
		{"ipv6", "::1", "a.test", "UPSTREAM"},
		{"no domains", "1.1.1.1", "# comment\n", "empty"},
		{"unicode", "1.1.1.1", "ok.test\nK.test", ":2: not a plain host name"},
		{"long", "1.1.1.1", strings.Repeat("aaaaa.", 42) + "test", "not a plain host name"},
		{"wildcard", "1.1.1.1", "ok.test\n*.test", ":2: not a plain host name"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			write(t, filepath.Join(r.installDir, "allowlist.conf"), tt.data, 0o644)
			if status := r.run([]string{"dns", tt.upstream}); status != 1 || r.stdout.Len() != 0 || !strings.Contains(r.stderr.String(), tt.want) {
				t.Errorf("status %d, output %q, error %q", status, r.stdout, r.stderr)
			}
		})
	}
}

func TestUnreadablePolicy(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "list")
	if err != nil {
		t.Fatal(err)
	}
	path := f.Name()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := parseList(f, uint32(os.Geteuid()), nil, nil); err == nil {
		t.Errorf("stat after close: %v", err)
	}
	f, err = os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := parseList(f, uint32(os.Geteuid()), nil, nil); err == nil || !strings.Contains(err.Error(), "read") {
		t.Errorf("write-only list: %v", err)
	}
}

func TestLockErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	first, err := lock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockUntil(path, time.Now()); err == nil || !strings.Contains(err.Error(), "another devvm operation") {
		t.Errorf("lock contention: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if err := acquire(second, time.Now()); err == nil || !strings.Contains(err.Error(), "acquire lock") {
		t.Errorf("closed descriptor: %v", err)
	}
}

func TestFirewallFailureBoundaries(t *testing.T) {
	t.Run("render", func(t *testing.T) {
		previous := firewallPolicy
		t.Cleanup(func() { firewallPolicy = previous })
		firewallPolicy = template.Must(template.New("broken").Parse("{{.Missing}}"))
		r := newRig(t)
		if err := r.firewall(false); err == nil || !strings.Contains(err.Error(), "render firewall policy") || len(r.calls(t, "nft")) != 0 {
			t.Fatalf("render: %v", err)
		}
	})
	t.Run("missing policy directory", func(t *testing.T) {
		r := newRig(t)
		r.etcDir = filepath.Join(r.etcDir, "missing")
		if err := r.installPolicy("unused", nil); !os.IsNotExist(err) {
			t.Fatalf("install policy: %v", err)
		}
	})
	t.Run("closed staging file", func(t *testing.T) {
		r := newRig(t)
		f, err := os.CreateTemp(r.etcDir, "stage")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if err := r.commitPolicy(f, "unused", []byte("policy")); err == nil || !strings.Contains(err.Error(), "write candidate") || len(r.calls(t, "nft")) != 0 {
			t.Fatalf("write policy: %v", err)
		}
		if err := publish(f, "unused", nil, 0o600); err == nil {
			t.Fatal("published a closed file")
		}
	})
	t.Run("cannot replace saved rules", func(t *testing.T) {
		r := newRig(t)
		mkdir(t, filepath.Join(r.etcDir, "firewall.nft"), 0o755)
		if err := r.firewall(false); err == nil || !strings.Contains(err.Error(), "persist firewall policy") || len(r.calls(t, "nft -s")) != 0 {
			t.Fatalf("persist: %v", err)
		}
	})
	t.Run("cannot save applied rules", func(t *testing.T) {
		r := newRig(t)
		mkdir(t, filepath.Join(r.runDir, "devvm-firewall-applied", "inet"), 0o755)
		if err := r.snapshotFirewall(); err == nil || !strings.Contains(err.Error(), "snapshot inet") {
			t.Fatalf("snapshot: %v", err)
		}
	})
}

func TestProxyFailureBoundaries(t *testing.T) {
	for _, tt := range []struct{ name, path, want string }{
		{"lock", "lock", "open lock"},
		{"publish", "bogons", "publish bogons"},
		{"invalid address", "ip", "invalid local IPv4 address"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			switch tt.path {
			case "lock":
				mkdir(t, filepath.Join(r.runDir, "devvm-egress.lock"), 0o755)
			case "bogons":
				mkdir(t, filepath.Join(r.etcDir, "bogons"), 0o755)
			case "ip":
				write(t, filepath.Join(r.state, "addresses.json"), strings.ReplaceAll(addressesJSON, "192.0.2.90", "invalid"), 0o644)
			}
			if err := r.apply(); err == nil || !strings.Contains(err.Error(), tt.want) || len(r.calls(t, "systemctl")) != 0 || len(r.calls(t, "nft")) != 0 {
				t.Fatalf("apply: %v", err)
			}
		})
	}
	r := newRig(t)
	if err := r.validateIn(proxyFiles{}, filepath.Join(r.runDir, "missing")); err == nil || !strings.Contains(err.Error(), "publish bogons") || len(r.calls(t, "haproxy")) != 0 {
		t.Fatalf("validate: %v", err)
	}
}
