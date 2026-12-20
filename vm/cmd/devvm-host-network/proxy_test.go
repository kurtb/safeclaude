package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var testNetwork = network{Interface: "devvmbr0", Subnet: "10.63.0.0/24", ProxyIP: "10.63.0.1"}

func TestRenderBogonsRejectsInvalidAddress(t *testing.T) {
	for _, tt := range []struct{ name, local string }{
		{"unparsable", "localhost"},
		{"empty", ""},
		{"IPv6 address in the IPv4 family", "2001:db8::1"},
		{"address with a prefix length", "192.0.2.1/24"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			links := []link{
				{Name: "eth0", Addresses: []address{{Family: "inet", Local: "192.0.2.90"}}},
				{Name: "eth1", Addresses: []address{{Family: "inet", Local: tt.local}}},
			}
			got, err := renderBogons([]byte("127.0.0.0/8\n"), links)
			if err == nil || err.Error() != "invalid local IPv4 address on eth1" {
				t.Fatalf("renderBogons error = %v, want the interface named", err)
			}
			if got != nil {
				t.Errorf("renderBogons returned %q with an error", got)
			}
		})
	}
}

func TestReadProxyFiles(t *testing.T) {
	t.Run("missing directory", func(t *testing.T) {
		got := readProxyFiles(filepath.Join(t.TempDir(), "absent"))
		if got.config != nil || got.domains != nil || got.bogons != nil {
			t.Errorf("readProxyFiles(absent) = %q, want no content", got)
		}
	})
	t.Run("partial snapshot", func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "haproxy.cfg"), "config", 0o644)
		got := readProxyFiles(dir)
		if string(got.config) != "config" || got.domains != nil || got.bogons != nil {
			t.Errorf("readProxyFiles = %q, want only the config", got)
		}
	})
	t.Run("round trip", func(t *testing.T) {
		dir := t.TempDir()
		want := proxyFiles{[]byte("config\n"), []byte("a.example\n"), []byte("127.0.0.0/8\n")}
		if err := want.publish(dir); err != nil {
			t.Fatal(err)
		}
		got := readProxyFiles(dir)
		if string(got.config) != "config\n" || string(got.domains) != "a.example\n" || string(got.bogons) != "127.0.0.0/8\n" {
			t.Errorf("readProxyFiles after publish = %q, want %q", got, want)
		}
		// An unchanged snapshot must not restart the proxy.
		if action := proxyAction(got, want); action != "" {
			t.Errorf("proxyAction after a round trip = %q, want none", action)
		}
	})
}

func TestPublish(t *testing.T) {
	files := proxyFiles{[]byte("config\n"), []byte("a.example\n"), []byte("127.0.0.0/8\n")}
	t.Run("writes world-readable files", func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "haproxy.cfg"), "previous", 0o600)
		if err := files.publish(dir); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{
			"haproxy.cfg": "config\n", "allowed-domains": "a.example\n", "bogons": "127.0.0.0/8\n",
		} {
			path := filepath.Join(dir, name)
			if got := read(t, path); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			// HAProxy reads these as an unprivileged service user.
			if got := info.Mode().Perm(); got != 0o644 {
				t.Errorf("%s mode = %o, want 644", name, got)
			}
		}
		if got := entries(t, dir); len(got) != 3 {
			t.Errorf("directory holds %q, want the three published files", got)
		}
	})
	t.Run("missing directory", func(t *testing.T) {
		err := files.publish(filepath.Join(t.TempDir(), "absent"))
		if err == nil || !strings.HasPrefix(err.Error(), "publish bogons: ") {
			t.Errorf("publish error = %v, want the first file named", err)
		}
	})
}

func TestValidateProxy(t *testing.T) {
	candidate := func(r *rig) proxyFiles {
		return proxyFiles{
			config: []byte("acl allowed -f " + filepath.Join(r.etcDir, "allowed-domains") +
				"\nacl bogon -f " + filepath.Join(r.etcDir, "bogons") + "\n"),
			domains: []byte("a.example\n"),
			bogons:  []byte("127.0.0.0/8\n"),
		}
	}
	t.Run("accepted", func(t *testing.T) {
		r := newRig(t)
		if err := r.validateProxy(candidate(r)); err != nil {
			t.Fatalf("validateProxy: %v\n%s", err, r.stderr)
		}
		// HAProxy must check the candidate lists, not the ones in service.
		checked := read(t, filepath.Join(r.state, "checked.cfg"))
		if strings.Contains(checked, r.etcDir) || strings.Count(checked, filepath.Join(r.runDir, "devvm-proxy-")) != 2 {
			t.Errorf("checked config does not use the candidate lists:\n%s", checked)
		}
		if got, want := read(t, filepath.Join(r.state, "checked.lists")), "a.example\n127.0.0.0/8\n"; got != want {
			t.Errorf("lists beside the checked config = %q, want %q", got, want)
		}
		if got := entries(t, r.etcDir); len(got) != 0 {
			t.Errorf("validation published %q", got)
		}
		if got := entries(t, r.runDir); len(got) != 0 {
			t.Errorf("validation left %q behind", got)
		}
	})
	t.Run("rejected", func(t *testing.T) {
		r := newRig(t)
		t.Setenv("STUB_HAPROXY_REJECT", "1")
		err := r.validateProxy(candidate(r))
		if err == nil || err.Error() != "generated proxy config is invalid; keeping the existing one" {
			t.Fatalf("validateProxy error = %v, want the rejection", err)
		}
		if got := entries(t, r.etcDir); len(got) != 0 {
			t.Errorf("a rejected config published %q", got)
		}
		if got := entries(t, r.runDir); len(got) != 0 {
			t.Errorf("validation left %q behind", got)
		}
	})
	t.Run("missing runtime directory", func(t *testing.T) {
		r := newRig(t)
		r.runDir = filepath.Join(r.runDir, "absent")
		if err := r.validateProxy(candidate(r)); err == nil {
			t.Fatal("validateProxy = nil, want an error")
		}
		if got := r.calls(t, "haproxy "); len(got) != 0 {
			t.Errorf("haproxy ran without a candidate: %q", got)
		}
	})
}

func TestUpdateProxy(t *testing.T) {
	const (
		restart = "systemctl restart devvm-proxy.service"
		reload  = "systemctl reload devvm-proxy.service"
		note    = "note: proxy (re)started; any open connections from guests were cut\n"
	)
	files := proxyFiles{[]byte("config\n"), []byte("a.example\n"), []byte("127.0.0.0/8\n")}
	for _, tt := range []struct {
		name        string
		action      string
		env         string // stub switch to set
		wantAction  string // systemctl call that changes the service, if any
		wantErr     string
		wantApplied bool // the applied snapshot now holds files
		wantStdout  string
	}{
		{name: "unchanged and active"},
		{name: "reload", action: "reload", wantAction: reload, wantApplied: true},
		{name: "restart", action: "restart", wantAction: restart, wantApplied: true, wantStdout: note},
		{
			name: "inactive service is restarted", env: "STUB_PROXY_INACTIVE",
			wantAction: restart, wantApplied: true, wantStdout: note,
		},
		{
			name: "inactive service is restarted, not reloaded", action: "reload", env: "STUB_PROXY_INACTIVE",
			wantAction: restart, wantApplied: true, wantStdout: note,
		},
		{
			name: "failed restart", action: "restart", env: "STUB_PROXY_FAIL", wantAction: restart,
			wantErr: "devvm-proxy failed to start (journalctl -u devvm-proxy); guest egress requires the proxy",
		},
		{
			name: "failed reload", action: "reload", env: "STUB_PROXY_FAIL", wantAction: reload,
			wantErr: "devvm-proxy failed to start (journalctl -u devvm-proxy); guest egress requires the proxy",
		},
		{
			name: "failed unit reload", action: "restart", env: "STUB_DAEMON_RELOAD_FAIL",
			wantErr: "reload systemd units: exit status 1",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			if tt.env != "" {
				t.Setenv(tt.env, "1")
			}
			applied := filepath.Join(r.runDir, "devvm-proxy-applied")
			mkdir(t, applied, 0o755)
			previous := proxyFiles{[]byte("old config\n"), []byte("old.example\n"), []byte("old bogons\n")}
			if err := previous.publish(applied); err != nil {
				t.Fatal(err)
			}

			err := r.updateProxy(tt.action, applied, files)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("updateProxy: %v\n%s", err, r.stderr)
			case tt.wantErr != "" && (err == nil || err.Error() != tt.wantErr):
				t.Fatalf("updateProxy error = %v, want %q", err, tt.wantErr)
			}
			var want []string
			if tt.wantAction != "" {
				want = []string{tt.wantAction}
			}
			got := slices.DeleteFunc(r.calls(t, "systemctl "), func(call string) bool {
				return call != restart && call != reload
			})
			if !slices.Equal(got, want) {
				t.Errorf("service actions = %q, want %q", got, want)
			}
			wantSnapshot := previous
			if tt.wantApplied {
				wantSnapshot = files
			}
			snapshot := readProxyFiles(applied)
			if string(snapshot.config) != string(wantSnapshot.config) ||
				string(snapshot.domains) != string(wantSnapshot.domains) ||
				string(snapshot.bogons) != string(wantSnapshot.bogons) {
				t.Errorf("applied snapshot = %q, want %q", snapshot, wantSnapshot)
			}
			if got := r.stdout.String(); got != tt.wantStdout {
				t.Errorf("stdout = %q, want %q", got, tt.wantStdout)
			}
		})
	}
	t.Run("untrusted snapshot directory", func(t *testing.T) {
		r := newRig(t)
		applied := filepath.Join(r.runDir, "devvm-proxy-applied")
		mkdir(t, applied, 0o777)
		if err := r.updateProxy("restart", applied, files); err == nil || !strings.Contains(err.Error(), "must be root-owned") {
			t.Fatalf("updateProxy error = %v, want a trust error", err)
		}
		if got := entries(t, applied); len(got) != 0 {
			t.Errorf("snapshot written into an untrusted directory: %q", got)
		}
	})
}

func TestPrepareProxyFiles(t *testing.T) {
	t.Run("base list only", func(t *testing.T) {
		r := newRig(t)
		files, err := r.prepareProxyFiles(testNetwork)
		if err != nil {
			t.Fatalf("prepareProxyFiles: %v\n%s", err, r.stderr)
		}
		wantConfig := "resolvers system\n  parse-resolv-conf\nfrontend http\n  bind 10.63.0.1:3129\n" +
			"  acl allowed -f " + filepath.Join(r.etcDir, "allowed-domains") + "\n" +
			"  acl bogon -f " + filepath.Join(r.etcDir, "bogons") + "\n"
		if got := string(files.config); got != wantConfig {
			t.Errorf("config = %q, want %q", got, wantConfig)
		}
		if got, want := string(files.domains), "a.example\nb.example\n"; got != want {
			t.Errorf("domains = %q, want %q", got, want)
		}
		wantBogons := "127.0.0.0/8\n# this host's own addresses, at apply time\n10.99.0.1/32\n127.0.0.1/32\n192.0.2.90/32\n"
		if got := string(files.bogons); got != wantBogons {
			t.Errorf("bogons = %q, want %q", got, wantBogons)
		}
	})
	t.Run("trusted local list is included", func(t *testing.T) {
		r := newRig(t)
		write(t, filepath.Join(r.etcDir, "allowlist.local"), "extra.example\n", 0o644)
		files, err := r.prepareProxyFiles(testNetwork)
		if err != nil {
			t.Fatalf("prepareProxyFiles: %v\n%s", err, r.stderr)
		}
		if got, want := string(files.domains), "a.example\nb.example\nextra.example\n"; got != want {
			t.Errorf("domains = %q, want %q", got, want)
		}
	})
	for _, tt := range []struct {
		name    string
		setup   func(t *testing.T, r *rig)
		wantErr string
	}{
		{
			name: "group-writable local list",
			setup: func(t *testing.T, r *rig) {
				write(t, filepath.Join(r.etcDir, "allowlist.local"), "evil.example\n", 0o664)
			},
			wantErr: "must be root-owned",
		},
		{
			name: "symlinked local list",
			setup: func(t *testing.T, r *rig) {
				target := filepath.Join(r.state, "planted")
				write(t, target, "evil.example\n", 0o644)
				if err := os.Symlink(target, filepath.Join(r.etcDir, "allowlist.local")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "must be root-owned",
		},
		{
			name:    "parser rejects a list",
			setup:   func(t *testing.T, r *rig) { t.Setenv("STUB_ALLOWLIST_FAIL", "1") },
			wantErr: "read effective allowlist: exit status 1",
		},
		{
			name:    "interface addresses unavailable",
			setup:   func(t *testing.T, r *rig) { t.Setenv("STUB_IP_FAIL", "1") },
			wantErr: "read interface addresses",
		},
		{
			name: "missing proxy template",
			setup: func(t *testing.T, r *rig) {
				if err := os.Remove(filepath.Join(r.installDir, "haproxy.cfg")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "haproxy.cfg",
		},
		{
			name: "missing bogon list",
			setup: func(t *testing.T, r *rig) {
				if err := os.Remove(filepath.Join(r.installDir, "bogons.lst")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "bogons.lst",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			tt.setup(t, r)
			files, err := r.prepareProxyFiles(testNetwork)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("prepareProxyFiles error = %v, want one containing %q", err, tt.wantErr)
			}
			if files.config != nil || files.domains != nil || files.bogons != nil {
				t.Errorf("prepareProxyFiles returned %q with an error", files)
			}
		})
	}
}

func TestPrepareProxyFilesPinnedResolver(t *testing.T) {
	for _, tt := range []struct {
		name     string
		dns      string
		rig      bool   // the install directory holds the rig marker
		template string // replaces the installed proxy template when set
		want     string // text the config must hold when there is no error
		wantErr  string
	}{
		{name: "unset keeps the system resolver", want: "\n  parse-resolv-conf\n"},
		{name: "refused outside the rig", dns: "192.0.2.53:53", wantErr: "DEVVM_PROXY_DNS is for the test rig only; refusing"},
		{name: "pinned in the rig", dns: "192.0.2.53:5353", rig: true, want: "\n  nameserver pinned 192.0.2.53:5353\n"},
		{name: "address without a port", dns: "192.0.2.53", rig: true, wantErr: "DEVVM_PROXY_DNS must be ip:port"},
		{name: "host name", dns: "resolver.example:53", rig: true, wantErr: "DEVVM_PROXY_DNS must be ip:port"},
		{name: "IPv6 resolver", dns: "[2001:db8::53]:53", rig: true, wantErr: "DEVVM_PROXY_DNS must be ip:port"},
		{name: "trailing directive", dns: "192.0.2.53:53\n  nameserver b 198.51.100.1:53", rig: true, wantErr: "DEVVM_PROXY_DNS must be ip:port"},
		{
			name: "template without a resolver directive", dns: "192.0.2.53:53", rig: true,
			template: "frontend http\n", wantErr: "test rig requires one parse-resolv-conf directive",
		},
		{
			name: "template with two resolver directives", dns: "192.0.2.53:53", rig: true,
			template: "a\n  parse-resolv-conf\nb\n  parse-resolv-conf\n", wantErr: "test rig requires one parse-resolv-conf directive",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			t.Setenv("DEVVM_PROXY_DNS", tt.dns)
			if tt.rig {
				write(t, filepath.Join(r.installDir, ".egress-rig"), "", 0o644)
			}
			if tt.template != "" {
				write(t, filepath.Join(r.installDir, "haproxy.cfg"), tt.template, 0o644)
			}
			files, err := r.prepareProxyFiles(testNetwork)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("prepareProxyFiles error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("prepareProxyFiles: %v\n%s", err, r.stderr)
			}
			if !strings.Contains(string(files.config), tt.want) {
				t.Errorf("config lacks %q:\n%s", tt.want, files.config)
			}
			if tt.dns != "" && strings.Contains(string(files.config), "parse-resolv-conf") {
				t.Errorf("pinned config still reads the system resolver:\n%s", files.config)
			}
		})
	}
}

func TestApply(t *testing.T) {
	const (
		restart = "systemctl restart devvm-proxy.service"
		reload  = "systemctl reload devvm-proxy.service"
	)
	r := newRig(t)
	applied := filepath.Join(r.runDir, "devvm-proxy-applied")
	actions := func() []string {
		return slices.DeleteFunc(r.calls(t, "systemctl "), func(call string) bool {
			return call != restart && call != reload
		})
	}

	// First apply: nothing is known about the running proxy, so it restarts.
	if err := r.apply(); err != nil {
		t.Fatalf("apply: %v\n%s", err, r.stderr)
	}
	wantConfig := "resolvers system\n  parse-resolv-conf\nfrontend http\n  bind 10.63.0.1:3129\n" +
		"  acl allowed -f " + filepath.Join(r.etcDir, "allowed-domains") + "\n" +
		"  acl bogon -f " + filepath.Join(r.etcDir, "bogons") + "\n"
	wantBogons := "127.0.0.0/8\n# this host's own addresses, at apply time\n10.99.0.1/32\n127.0.0.1/32\n192.0.2.90/32\n"
	for _, dir := range []string{r.etcDir, applied} {
		for name, want := range map[string]string{
			"haproxy.cfg": wantConfig, "allowed-domains": "a.example\nb.example\n", "bogons": wantBogons,
		} {
			if got := read(t, filepath.Join(dir, name)); got != want {
				t.Errorf("%s = %q, want %q", filepath.Join(dir, name), got, want)
			}
		}
	}
	policy := read(t, filepath.Join(r.etcDir, "firewall.nft"))
	if !strings.Contains(policy, `iifname "dvmp-1234abcd" ip saddr 10.99.0.1/27 return`) {
		t.Error("the saved firewall policy lacks the project bridge")
	}
	if got := read(t, filepath.Join(r.state, "loaded")); got != policy {
		t.Error("the saved firewall policy differs from the one nft loaded")
	}
	wantFirewallSnapshots(t, r)
	if got, want := actions(), []string{restart}; !slices.Equal(got, want) {
		t.Errorf("service actions on first apply = %q, want %q", got, want)
	}
	wantStdout := "note: proxy (re)started; any open connections from guests were cut\n" +
		"devvm host egress on devvmbr0 (10.63.0.0/24): by-name proxy (2 hosts) + allowlist DNS + default-deny\n"
	if got := r.stdout.String(); got != wantStdout {
		t.Errorf("stdout = %q, want %q", got, wantStdout)
	}
	if got := entries(t, r.runDir); !slices.Equal(got, []string{
		"devvm-egress.lock", "devvm-firewall-applied", "devvm-firewall.lock", "devvm-proxy-applied",
	}) {
		t.Errorf("%s holds %q after apply", r.runDir, got)
	}

	// Second apply: nothing changed, so open guest connections survive.
	r.clearCalls(t)
	if err := r.apply(); err != nil {
		t.Fatalf("second apply: %v\n%s", err, r.stderr)
	}
	if got := actions(); len(got) != 0 {
		t.Errorf("service actions on an unchanged apply = %q, want none", got)
	}
	if got := r.calls(t, "nft -f "); len(got) != 1 {
		t.Errorf("unchanged apply loaded the firewall %d times, want 1", len(got))
	}

	// An added host only needs a reload.
	r.clearCalls(t)
	write(t, filepath.Join(r.etcDir, "allowlist.local"), "extra.example\n", 0o644)
	if err := r.apply(); err != nil {
		t.Fatalf("apply with an added host: %v\n%s", err, r.stderr)
	}
	if got, want := actions(), []string{reload}; !slices.Equal(got, want) {
		t.Errorf("service actions after adding a host = %q, want %q", got, want)
	}
	for _, dir := range []string{r.etcDir, applied} {
		if got, want := read(t, filepath.Join(dir, "allowed-domains")), "a.example\nb.example\nextra.example\n"; got != want {
			t.Errorf("%s/allowed-domains = %q, want %q", dir, got, want)
		}
	}

	// A removed host must cut connections already open to it.
	r.clearCalls(t)
	if err := os.Remove(filepath.Join(r.etcDir, "allowlist.local")); err != nil {
		t.Fatal(err)
	}
	if err := r.apply(); err != nil {
		t.Fatalf("apply with a removed host: %v\n%s", err, r.stderr)
	}
	if got, want := actions(), []string{restart}; !slices.Equal(got, want) {
		t.Errorf("service actions after removing a host = %q, want %q", got, want)
	}
}

func TestApplyStopsBeforeChangingTheHost(t *testing.T) {
	for _, tt := range []struct {
		name    string
		setup   func(t *testing.T, r *rig)
		wantErr string
	}{
		{
			name:    "world-writable install directory",
			setup:   func(t *testing.T, r *rig) { chmod(t, r.installDir, 0o777) },
			wantErr: "must be root-owned, not group/world-writable, and not a symlink; run install-host.sh",
		},
		{
			name:    "group-writable parser",
			setup:   func(t *testing.T, r *rig) { chmod(t, filepath.Join(r.installDir, "allowlist.py"), 0o664) },
			wantErr: "allowlist.py must be root-owned",
		},
		{
			name:    "world-writable base allowlist",
			setup:   func(t *testing.T, r *rig) { chmod(t, filepath.Join(r.installDir, "allowlist.conf"), 0o646) },
			wantErr: "allowlist.conf must be root-owned",
		},
		{
			name:    "group-writable proxy template",
			setup:   func(t *testing.T, r *rig) { chmod(t, filepath.Join(r.installDir, "haproxy.cfg"), 0o664) },
			wantErr: "haproxy.cfg must be root-owned",
		},
		{
			name: "symlinked bogon list",
			setup: func(t *testing.T, r *rig) {
				path := filepath.Join(r.installDir, "bogons.lst")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(r.installDir, "allowlist.conf"), path); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "bogons.lst must be root-owned",
		},
		{
			name: "missing base allowlist",
			setup: func(t *testing.T, r *rig) {
				if err := os.Remove(filepath.Join(r.installDir, "allowlist.conf")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "run install-host.sh",
		},
		{
			name:    "install files with another owner",
			setup:   func(t *testing.T, r *rig) { r.rootUID++ },
			wantErr: "must be root-owned",
		},
		{
			name: "group-writable local allowlist",
			setup: func(t *testing.T, r *rig) {
				write(t, filepath.Join(r.etcDir, "allowlist.local"), "evil.example\n", 0o664)
			},
			wantErr: "allowlist.local must be root-owned",
		},
		{
			name:    "world-writable configuration directory",
			setup:   func(t *testing.T, r *rig) { chmod(t, r.etcDir, 0o777) },
			wantErr: "must be root-owned",
		},
		{
			name: "haproxy not installed",
			setup: func(t *testing.T, r *rig) {
				if err := os.Remove(filepath.Join(filepath.Dir(r.python), "bin", "haproxy")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "haproxy is not installed (apt install haproxy)",
		},
		{
			name: "proxy unit not installed",
			setup: func(t *testing.T, r *rig) {
				if err := os.Remove(r.proxyUnit); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "check devvm-proxy.service",
		},
		{
			name:    "invalid proxy address",
			setup:   func(t *testing.T, r *rig) { t.Setenv("DEVVM_PROXY_IP", "proxy.example") },
			wantErr: "DEVVM_PROXY_IP must be an IPv4 address",
		},
		{
			name:    "resolver override outside the rig",
			setup:   func(t *testing.T, r *rig) { t.Setenv("DEVVM_PROXY_DNS", "192.0.2.53:53") },
			wantErr: "DEVVM_PROXY_DNS is for the test rig only; refusing",
		},
		{
			name:    "parser rejects the allowlist",
			setup:   func(t *testing.T, r *rig) { t.Setenv("STUB_ALLOWLIST_FAIL", "1") },
			wantErr: "read effective allowlist",
		},
		{
			name:    "haproxy rejects the config",
			setup:   func(t *testing.T, r *rig) { t.Setenv("STUB_HAPROXY_REJECT", "1") },
			wantErr: "generated proxy config is invalid; keeping the existing one",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			// The configuration in service before the refused apply.
			previous := map[string]string{
				"haproxy.cfg": "previous config\n", "allowed-domains": "previous.example\n",
				"bogons": "previous bogons\n", "firewall.nft": "previous policy\n",
			}
			for name, data := range previous {
				write(t, filepath.Join(r.etcDir, name), data, 0o644)
			}
			tt.setup(t, r)

			err := r.apply()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("apply error = %v, want one containing %q", err, tt.wantErr)
			}
			for name, want := range previous {
				if got := read(t, filepath.Join(r.etcDir, name)); got != want {
					t.Errorf("%s = %q, want it unchanged", name, got)
				}
			}
			if got := r.calls(t, "nft "); len(got) != 0 {
				t.Errorf("nft ran after the refusal: %q", got)
			}
			if got := r.calls(t, "systemctl "); len(got) != 0 {
				t.Errorf("systemctl ran after the refusal: %q", got)
			}
			if exists(t, filepath.Join(r.runDir, "devvm-proxy-applied")) {
				t.Error("a refused apply recorded an applied proxy snapshot")
			}
		})
	}
}

func TestApplyLeavesProxyAloneWhenFirewallIsRejected(t *testing.T) {
	r := newRig(t)
	write(t, filepath.Join(r.etcDir, "firewall.nft"), "previous policy\n", 0o644)
	t.Setenv("STUB_NFT_REJECT", "1")
	if err := r.apply(); err == nil || !strings.HasPrefix(err.Error(), "load firewall policy: ") {
		t.Fatalf("apply error = %v, want the firewall rejection", err)
	}
	if got := read(t, filepath.Join(r.etcDir, "firewall.nft")); got != "previous policy\n" {
		t.Errorf("saved firewall policy = %q, want the previous one", got)
	}
	if got := r.calls(t, "systemctl "); len(got) != 0 {
		t.Errorf("systemctl ran without a firewall: %q", got)
	}
	if exists(t, filepath.Join(r.runDir, "devvm-proxy-applied")) {
		t.Error("a failed apply recorded an applied proxy snapshot")
	}
}

func TestApplyRetriesProxyAfterFailedStart(t *testing.T) {
	r := newRig(t)
	t.Setenv("STUB_PROXY_FAIL", "1")
	if err := r.apply(); err == nil || !strings.HasPrefix(err.Error(), "devvm-proxy failed to start") {
		t.Fatalf("apply error = %v, want the proxy failure", err)
	}
	if exists(t, filepath.Join(r.runDir, "devvm-proxy-applied")) {
		t.Fatal("a failed proxy start recorded an applied snapshot")
	}
	if strings.Contains(r.stdout.String(), "devvm host egress on") {
		t.Errorf("a failed apply reported success: %q", r.stdout)
	}

	// The same configuration must restart the proxy once the fault is fixed.
	t.Setenv("STUB_PROXY_FAIL", "")
	r.clearCalls(t)
	if err := r.apply(); err != nil {
		t.Fatalf("apply after the fix: %v\n%s", err, r.stderr)
	}
	if got := r.calls(t, "systemctl restart "); len(got) != 1 {
		t.Errorf("restarts after the fix = %q, want one", got)
	}
}
