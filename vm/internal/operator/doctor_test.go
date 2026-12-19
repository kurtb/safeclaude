package operator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDoctorReportsChecksBeforeNetworkFailure(t *testing.T) {
	bin := mockPath(t)
	vmDir := t.TempDir()
	hostDir := filepath.Join(vmDir, "host")
	if err := os.Mkdir(hostDir, 0o700); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(hostDir, "check-packages.py"), "raise SystemExit(0)\n", 0o600)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DEVVM_CHECKOUT", t.TempDir())
	put(t, filepath.Join(bin, "incus"), `#!/bin/sh
[ "$*" = 'config device get devvm-demo-12345678 eth0 network' ] || exit 23
echo custom-bridge
`, 0o700)
	put(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
exit 1
`, 0o700)
	put(t, filepath.Join(bin, "ss"), `#!/bin/sh
echo 'LISTEN 0 1024 10.63.0.1:3129 0.0.0.0:*'
echo 'LISTEN 0 1024 10.63.0.1:3130 0.0.0.0:*'
`, 0o700)
	out, stderr, err := runAt(t, vmDir, "doctor")
	if !errors.Is(err, ErrChecksFailed) {
		t.Fatalf("doctor error = %v; want ErrChecksFailed", err)
	}
	assertContains := func(output string, lines ...string) {
		t.Helper()
		for _, line := range lines {
			if !strings.Contains(output, line) {
				t.Errorf("output = %q; missing %q", output, line)
			}
		}
	}
	assertContains(out,
		"OK    HTTP and HTTPS proxy listeners",
		"SKIP  host VS Code Remote-SSH defaults (advisory; no VS Code user data found)")
	assertContains(stderr,
		"FAIL  installed base allowlist matches ",
		"FAIL  dedicated HAProxy service active",
		"FAIL  devvm-demo-12345678 is attached to an unexpected network: custom-bridge")
	if strings.Contains(out, "guest smoke test") || strings.Contains(stderr, "guest smoke test") {
		t.Fatal("ran guest smoke test for an unexpected network")
	}
}

func TestVSCodeSettings(t *testing.T) {
	const recommended = `{
  // devvm: no Git credential handoff or port forwarding
  "remote.autoForwardPorts": false,
  "git.terminalAuthentication": false, /* block */
  "github.gitAuthentication": false,
  "git.useIntegratedAskPass": false,
  "url": "https://example.invalid/a//b,}",
}`
	const separate = "separate VS Code instance with no signed-in accounts"
	for _, tc := range []struct {
		name, status string
		files        map[string]string
		want         []string
		absent       string
	}{
		{name: "no user data", status: "SKIP"},
		{name: "default profile with JSONC", status: "INFO",
			files:  map[string]string{"Code/User/settings.json": recommended},
			want:   []string{"profile 'Default' sets all recommended defaults", "cannot tell which profile a connection uses", "guest settings can override them", separate},
			absent: "required values"},
		{name: "incomplete settings", status: "WARN",
			files:  map[string]string{"Code/User/settings.json": `{"remote.autoForwardPorts": false, "git.terminalAuthentication": true}`},
			want:   []string{`"git.terminalAuthentication": false`, `"github.gitAuthentication": false`, `"git.useIntegratedAskPass": false`, "Code in the guest can override these defaults", separate},
			absent: `"remote.autoForwardPorts": false`},
		{name: "dedicated profile", status: "INFO", files: map[string]string{
			"Code/User/settings.json":                "{}",
			"Code/User/profiles/-1a2b/settings.json": recommended,
			"Code/User/globalStorage/storage.json":   `{"userDataProfiles":[{"location":"-1a2b","name":"devvm"}]}`,
		}, want: []string{"profile 'devvm' sets all recommended defaults", "profile 'Default' needs:"}},
		{name: "separate data directory", status: "INFO", files: map[string]string{"devvm-vscode/User/settings.json": recommended},
			want: []string{"devvm-vscode profile 'Default' sets all recommended defaults"}},
		{name: "unparseable settings", status: "WARN", files: map[string]string{"Code/User/settings.json": `{"remote.autoForwardPorts": false`}, want: []string{"cannot parse"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", config)
			t.Setenv("HOME", "/nonexistent")
			for file, data := range tc.files {
				path := filepath.Join(config, file)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				put(t, path, data, 0600)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var out, stderr strings.Builder
			c := commands{ctx: ctx, vmDir: "../..", stdout: &out, stderr: &stderr}
			c.checkVSCode()
			if ctx.Err() != nil || strings.Contains(out.String()+stderr.String(), "FAIL") {
				t.Fatalf("expected advisory only: %v, stdout=%q stderr=%q", ctx.Err(), out.String(), stderr.String())
			}
			for _, want := range append(tc.want, tc.status+"  host VS Code Remote-SSH defaults (advisory") {
				if !strings.Contains(out.String(), want) {
					t.Errorf("missing %q in %q", want, out.String())
				}
			}
			if tc.absent != "" && strings.Contains(out.String(), tc.absent) {
				t.Errorf("unexpected %q in %q", tc.absent, out.String())
			}
		})
	}
}

func TestProjectDeviceProblem(t *testing.T) {
	const (
		name    = "devvm-demo-12345678"
		net     = "dvmp-12345678"
		allowed = `[{"name":"devvm-demo-12345678","expanded_devices":{
			"eth0":{"type":"nic","network":"dvmp-12345678"},
			"root":{"type":"disk","path":"/","pool":"default"},
			"unused":{"type":"none"}},"expanded_config":{}}]`
	)
	for _, tc := range []struct{ name, data, want string }{
		{"managed root and NIC", allowed, ""},
		{"no instance", "[]", "Expected one managed root disk"},
		{"unexpected network", strings.Replace(allowed, net, "other", 1), "Expected one managed root disk"},
		{"unreadable config", strings.Replace(allowed, `"expanded_config":{}`, `"expanded_config":null`, 1), "Could not read the effective config"},
		{"extra profile device", strings.Replace(allowed, `"type":"none"`, `"type":"proxy"`, 1), "Expected one managed root disk"},
		{"raw overrides", strings.Replace(allowed, `"expanded_config":{}`, `"expanded_config":{"raw.qemu":"","raw.apparmor":""}`, 1), "raw.apparmor, raw.qemu"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := projectDeviceProblem([]byte(tc.data), name, net)
			if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Errorf("problem = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestDomainsFromDNS(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		want         []string
	}{
		{"entries in order", "no-resolv\nserver=/a.test/1.1.1.1\nserver=/b.test/1.1.1.1", []string{"a.test", "b.test"}},
		{"invalid hostname", "no-resolv\nserver=/*.test/1.1.1.1", nil},
		{"no domains", "no-resolv", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := domainsFromDNS(tc.config)
			if ok != (tc.want != nil) || !slices.Equal(got, tc.want) {
				t.Errorf("domains = %v, ok = %v; want %v", got, ok, tc.want)
			}
		})
	}
}

func TestLegacyFirewallReadback(t *testing.T) {
	readback := "\n\t" + strings.ReplaceAll(legacyFirewall, "\n", "\n\t\t") + "\n"
	if got := normalizeLegacyFirewall(readback); got != legacyFirewall {
		t.Errorf("whitespace normalization changed the rules: %q", got)
	}
	changed := strings.Replace(readback, "policy accept;", "policy drop;", 1)
	if normalizeLegacyFirewall(changed) == legacyFirewall {
		t.Error("changed policy still matched legacy readback")
	}
}

func TestRestoreHook(t *testing.T) {
	const current = "devvm-host-network firewall --restore"
	const old = "host-firewall.sh --restore"
	for _, tt := range []struct {
		name, command        string
		native, legacy, want bool
	}{
		{"current unit", current, true, false, true},
		{"before daemon reload", old, true, true, true},
		{"missing old path", old, true, false, false},
		{"missing binary", current, false, true, false},
		{"regenerate instead of restore", "devvm-host-network firewall", true, true, false},
		{"extra argument", current + " extra", true, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hooks := "{ argv[]=/usr/local/lib/devvm/" + tt.command + " ; ignore_errors=no }"
			if got := hasRestoreHook(hooks, tt.native, tt.legacy); got != tt.want {
				t.Errorf("hasRestoreHook = %v, want %v", got, tt.want)
			}
		})
	}
}
