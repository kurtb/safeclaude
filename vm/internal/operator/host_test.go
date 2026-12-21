package operator

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kurtb/safeclaude/vm/internal/lifecycle"
)

const (
	doctorVM  = "devvm-demo-12345678"
	doctorNet = "dvmp-12345678"

	doctorDNS = "no-resolv\nserver=/base.test/1.1.1.1\nserver=/extra.test/1.1.1.1"

	// Every answer of a healthy host; one TEST_* variable breaks one check.
	doctorIncus = `#!/bin/sh
if [ "$*" = "${TEST_FAIL_COMMAND-}" ]; then exit 17; fi
case "$*" in
  "config device get $TEST_VM eth0 network") echo "${TEST_NET}" ;;
  "list $TEST_VM --format json")
    printf '[{"name":"%s","status":"%s","expanded_config":{},"expanded_devices":{"eth0":{"type":"nic","network":"%s"},"root":{"type":"disk","path":"/","pool":"default"}%s}}]\n' \
      "$TEST_VM" "${TEST_STATUS-Running}" "$TEST_NET" "${TEST_DEVICE-}" ;;
  "network get $TEST_NET raw.dnsmasq") printf '%s\n' "$TEST_DNS" ;;
  "network get $TEST_NET ipv4.address") echo 10.63.7.1/24 ;;
  *'-- test -x /usr/local/bin/devvm-guest') exit 0 ;;
  *'devvm-guest doctor base.test extra.test')
    if [ -n "${TEST_GUEST_OUTPUT-}" ]; then
      printf '%s' "$TEST_GUEST_OUTPUT"
      printf '%s' "$TEST_GUEST_OUTPUT" >&2
    fi
    echo 'guest checks ran'; exit "${TEST_GUEST-0}" ;;
  *) echo "unexpected incus $*" >&2; exit 23 ;;
esac
`
	doctorSudo = `#!/bin/sh
case "$*" in
  *'devvm-host-network dns '*) echo no-resolv ;;
  'nft -s list table '*) cat "$TEST_LIVE/$5" ;;
  *'devvm-host-network usage '*) echo '3/256 active on 10.63.7.0/24' ;;
  *) exec "$@" ;;
esac
`
	doctorSystemctl = `#!/bin/sh
case "$1" in
  is-active) exit "${TEST_PROXY-0}" ;;
  show) echo "{ argv[]=$TEST_DIR/devvm-host-network firewall --restore ; ignore_errors=no }" ;;
esac
`
)

// healthyHost lays out an installed, applied host that passes every doctor check.
func healthyHost(t *testing.T) (c commands, stdout, stderr *bytes.Buffer) {
	t.Helper()
	bin := mockPath(t)
	old := checkDNSMasq
	t.Cleanup(func() { checkDNSMasq = old })
	checkDNSMasq = func(context.Context) error { return nil }
	host := hostState{
		files:    lifecycle.HostFiles{Dir: t.TempDir(), Etc: t.TempDir(), Owner: uint32(os.Getuid())},
		proxyRun: t.TempDir(),
		nftRun:   t.TempDir(),
	}
	for _, dir := range []string{host.files.Dir, host.files.Etc} {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	live := t.TempDir()
	vmDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DEVVM_CHECKOUT", "")
	t.Setenv("DEVVM_DNS_UPSTREAM", "")
	t.Setenv("TEST_FAIL_COMMAND", "")
	t.Setenv("TEST_GUEST_OUTPUT", "")
	t.Setenv("TEST_VM", doctorVM)
	t.Setenv("TEST_NET", doctorNet)
	t.Setenv("TEST_DNS", doctorDNS)
	t.Setenv("TEST_DIR", host.files.Dir)
	t.Setenv("TEST_LIVE", live)

	put(t, filepath.Join(bin, "incus"), doctorIncus, 0o700)
	put(t, filepath.Join(bin, "sudo"), doctorSudo, 0o700)
	put(t, filepath.Join(bin, "systemctl"), doctorSystemctl, 0o700)
	put(t, filepath.Join(bin, "ss"), "#!/bin/sh\necho 'LISTEN 0 1024 10.63.0.1:3129 0.0.0.0:*'\necho 'LISTEN 0 1024 10.63.0.1:3130 0.0.0.0:*'\n", 0o700)

	dir, etc := host.files.Dir, host.files.Etc
	put(t, filepath.Join(dir, "allowlist.conf"), "base.test\n", 0o644)
	put(t, filepath.Join(vmDir, "allowlist.conf"), "base.test\n", 0o644)
	put(t, filepath.Join(etc, "allowlist.local"), "extra.test\n", 0o644)
	put(t, filepath.Join(dir, "devvm-host-network"), "", 0o755)
	put(t, filepath.Join(dir, "haproxy.cfg"), "bind @PROXY_IP@\nacl ok -f @DOMAINS@\nacl bad -f @BOGONS@\n", 0o644)
	policy := "bind 10.63.0.1\nacl ok -f " + etc + "/allowed-domains\nacl bad -f " + etc + "/bogons\n"
	for name, data := range map[string]string{
		"haproxy.cfg": policy, "bogons": "10.0.0.0/8\n", "allowed-domains": "base.test\nextra.test\n",
	} {
		put(t, filepath.Join(etc, name), data, 0o644)
		put(t, filepath.Join(host.proxyRun, name), data, 0o644)
	}
	for _, family := range []string{"inet", "bridge"} {
		put(t, filepath.Join(host.nftRun, family), "table "+family+" devvm {}\n", 0o644)
		put(t, filepath.Join(live, family), "table "+family+" devvm {}\n", 0o644)
	}

	stdout, stderr = new(bytes.Buffer), new(bytes.Buffer)
	return commands{host: host, name: doctorVM, vmDir: vmDir, stdout: stdout, stderr: stderr}, stdout, stderr
}

func TestDoctorHealthyHost(t *testing.T) {
	c, stdout, stderr := healthyHost(t)
	if err := c.doctor(t.Context()); err != nil {
		t.Fatalf("doctor() = %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if strings.Contains(stdout.String()+stderr.String(), "FAIL") {
		t.Errorf("healthy host reported a failure:\n%s%s", stdout, stderr)
	}
	for _, want := range []string{
		"OK    installed base allowlist matches ",
		"OK    dedicated HAProxy service active",
		"OK    by-name proxy policy matches the installed template",
		"OK    effective Incus devices limited to root disk and project NIC, no raw.* config",
		"OK    host nftables enforcement (" + doctorNet + ")",
		"OK    allowlist-only DNS on " + doctorNet,
		"OK    proxy loaded installed base list plus local extras",
		"Checking 2 allowlisted domains inside " + doctorVM,
		"guest checks ran",
		"OK    guest smoke test",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("missing %q in:\n%s", want, stdout)
		}
	}
}

// Each case breaks one thing on a healthy host; doctor must name it and fail.
func TestDoctorFindsDrift(t *testing.T) {
	for _, tt := range []struct {
		name     string
		drift    func(t *testing.T, c *commands)
		want     string
		skipsVM  bool // doctor must stop before running anything in the guest
		wantPass string
	}{
		{
			name: "network query failed",
			drift: func(t *testing.T, _ *commands) {
				t.Setenv("TEST_FAIL_COMMAND", "config device get "+doctorVM+" eth0 network")
			},
			want:    "FAIL  could not read the network for " + doctorVM + ": exit status 17",
			skipsVM: true,
		},
		{
			name: "instance query failed",
			drift: func(t *testing.T, _ *commands) {
				t.Setenv("TEST_FAIL_COMMAND", "list "+doctorVM+" --format json")
			},
			want:    "could not read the effective config of " + doctorVM,
			skipsVM: true,
		},
		{
			name: "dnsmasq query failed",
			drift: func(t *testing.T, _ *commands) {
				t.Setenv("TEST_FAIL_COMMAND", "network get "+doctorNet+" raw.dnsmasq")
			},
			want:    "FAIL  could not read raw.dnsmasq on " + doctorNet + ": exit status 17",
			skipsVM: true,
		},
		{
			name: "guest CLI probe failed",
			drift: func(t *testing.T, _ *commands) {
				t.Setenv("TEST_FAIL_COMMAND", "exec -T "+doctorVM+" -- test -x /usr/local/bin/devvm-guest")
			},
			want:    "check guest CLI: exit status 17\nFAIL  guest smoke test",
			skipsVM: true,
		},
		{
			name: "proxy configuration missing",
			drift: func(t *testing.T, c *commands) {
				if err := os.Remove(filepath.Join(c.host.files.Etc, "haproxy.cfg")); err != nil {
					t.Fatal(err)
				}
			},
			want: "FAIL  by-name proxy policy matches the installed template",
		},
		{
			name: "checkout allowlist differs from the installed one",
			drift: func(t *testing.T, c *commands) {
				put(t, filepath.Join(c.vmDir, "allowlist.conf"), "other.test\n", 0o644)
			},
			want: "FAIL  installed base allowlist matches ",
		},
		{
			name:  "proxy service down",
			drift: func(t *testing.T, _ *commands) { t.Setenv("TEST_PROXY", "3") },
			want:  "FAIL  dedicated HAProxy service active",
		},
		{
			name: "proxy policy edited by hand",
			drift: func(t *testing.T, c *commands) {
				put(t, filepath.Join(c.host.files.Etc, "haproxy.cfg"), "bind 0.0.0.0\n", 0o644)
			},
			want: "FAIL  by-name proxy policy matches the installed template",
		},
		{
			name: "allowlist changed since the last proxy apply",
			drift: func(t *testing.T, c *commands) {
				put(t, filepath.Join(c.host.files.Etc, "allowed-domains"), "base.test\n", 0o644)
			},
			want: "FAIL  allowed-domains matches the last successful proxy apply",
		},
		{
			name: "proxy loaded a stale list",
			drift: func(t *testing.T, c *commands) {
				put(t, filepath.Join(c.host.proxyRun, "allowed-domains"), "base.test\n", 0o644)
			},
			want: "FAIL  proxy loaded installed base list plus local extras",
		},
		{
			name:  "extra device on the instance",
			drift: func(t *testing.T, _ *commands) { t.Setenv("TEST_DEVICE", `,"home":{"type":"disk","source":"/home"}`) },
			want:  "FAIL  effective Incus devices limited to root disk and project NIC, no raw.* config",
		},
		{
			name: "live firewall differs from the applied one",
			drift: func(t *testing.T, _ *commands) {
				put(t, filepath.Join(os.Getenv("TEST_LIVE"), "bridge"), "table bridge devvm { accept }\n", 0o644)
			},
			want: "FAIL  host nftables enforcement (" + doctorNet + ")",
		},
		{
			name: "firewall readback missing",
			drift: func(t *testing.T, c *commands) {
				if err := os.Remove(filepath.Join(c.host.nftRun, "inet")); err != nil {
					t.Fatal(err)
				}
			},
			want: "inet devvm differs from the applied firewall (or has no readback)",
		},
		{
			name: "nftables.service would not restore the firewall",
			drift: func(t *testing.T, _ *commands) {
				t.Setenv("TEST_DIR", "/somewhere/else")
			},
			want: "nftables.service ExecStartPost does not restore the devvm firewall",
		},
		{
			name:  "bridge DNS no longer matches the allowlist",
			drift: func(t *testing.T, _ *commands) { t.Setenv("TEST_DNS", "no-resolv\nserver=/base.test/1.1.1.1") },
			want:  "FAIL  allowlist-only DNS on " + doctorNet,
		},
		{
			name:    "unsafe installed policy",
			drift:   func(t *testing.T, c *commands) { c.host.files.Owner++ },
			want:    "FAIL  could not render the installed allowlist: missing or unsafe installed allowlist files",
			skipsVM: true,
		},
		{
			name: "privileged helper returned incomplete policy",
			drift: func(t *testing.T, c *commands) {
				if os.Geteuid() == 0 {
					t.Skip("root can read private extras")
				}
				if err := os.Chmod(filepath.Join(c.host.files.Etc, "allowlist.local"), 0); err != nil {
					t.Fatal(err)
				}
				t.Setenv("TEST_DNS", "no-resolv")
			},
			want:    "FAIL  installed base list and extras must contain exact hostnames",
			skipsVM: true,
		},
		{
			name: "allowlist with no hostnames",
			drift: func(t *testing.T, c *commands) {
				put(t, filepath.Join(c.host.files.Dir, "allowlist.conf"), "", 0o644)
				put(t, filepath.Join(c.vmDir, "allowlist.conf"), "", 0o644)
				put(t, filepath.Join(c.host.files.Etc, "allowlist.local"), "", 0o644)
				t.Setenv("TEST_DNS", "no-resolv")
			},
			want:    "the allowlist is empty",
			skipsVM: true,
		},
		{
			name:     "stopped VM",
			drift:    func(t *testing.T, _ *commands) { t.Setenv("TEST_STATUS", "Stopped") },
			want:     "FAIL  " + doctorVM + " must be running for guest checks",
			skipsVM:  true,
			wantPass: "OK    host nftables enforcement (" + doctorNet + ")",
		},
		{
			name:  "guest checks fail",
			drift: func(t *testing.T, _ *commands) { t.Setenv("TEST_GUEST", "1") },
			want:  "FAIL  guest smoke test",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, stdout, stderr := healthyHost(t)
			tt.drift(t, &c)
			if err := c.doctor(t.Context()); !errors.Is(err, ErrChecksFailed) {
				t.Fatalf("doctor() = %v, want ErrChecksFailed\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
			}
			if !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("missing %q in stderr:\n%s", tt.want, stderr)
			}
			if tt.wantPass != "" && !strings.Contains(stdout.String(), tt.wantPass) {
				t.Errorf("missing %q in stdout:\n%s", tt.wantPass, stdout)
			}
			if ran := strings.Contains(stdout.String(), "guest checks ran"); ran == tt.skipsVM {
				t.Errorf("guest checks ran = %t, want %t", ran, !tt.skipsVM)
			}
		})
	}
}

func TestDoctorSkipsComparingTheInstalledAllowlistWithItself(t *testing.T) {
	c, stdout, stderr := healthyHost(t)
	c.vmDir = c.host.files.Dir
	if err := c.doctor(t.Context()); err != nil {
		t.Fatalf("doctor() = %v\n%s", err, stderr)
	}
	if !strings.Contains(stdout.String(), "SKIP  source allowlist comparison") {
		t.Errorf("missing skip note:\n%s", stdout)
	}
}

func TestLegacyBridgeFirewall(t *testing.T) {
	for _, tt := range []struct {
		name string
		live string
		want bool
	}{
		{"original shared-bridge table", "\t" + strings.ReplaceAll(legacyFirewall, "\n", "\n\t") + "\n", true},
		{"table with an added rule", strings.Replace(legacyFirewall, "counter reject", "accept", 1), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _, _ := healthyHost(t)
			// A host from before readbacks and the Go egress command existed.
			if err := os.Remove(filepath.Join(c.host.files.Dir, "devvm-host-network")); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(c.host.nftRun); err != nil {
				t.Fatal(err)
			}
			put(t, filepath.Join(os.Getenv("TEST_LIVE"), "inet"), tt.live, 0o644)
			if got := c.checkFirewall(t.Context(), legacyBridge); got != tt.want {
				t.Errorf("checkFirewall(%s) = %t, want %t", legacyBridge, got, tt.want)
			}
		})
	}
}

func TestProxyUsageReport(t *testing.T) {
	// Keep the Unix socket name short even with a long TMPDIR.
	t.Chdir(t.TempDir())
	host := installedHost
	host.proxyRun = "proxy"
	testProxyUsage(t, host)
}

// A guest that emits escape sequences must not erase earlier host results.
func TestDoctorFiltersGuestEscapes(t *testing.T) {
	c, stdout, stderr := healthyHost(t)
	t.Setenv("TEST_PROXY", "3")
	t.Setenv("TEST_GUEST_OUTPUT", "\x1b[1A\x1b[2K\u009b2KOK    dedicated HAProxy service active\n")
	if err := c.doctor(t.Context()); !errors.Is(err, ErrChecksFailed) {
		t.Fatalf("doctor() = %v, want ErrChecksFailed\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	for name, out := range map[string]string{"stdout": stdout.String(), "stderr": stderr.String()} {
		if strings.ContainsAny(out, "\x1b\u009b") {
			t.Errorf("%s contains a raw control sequence: %q", name, out)
		}
		if !strings.Contains(out, `\x1b[1A\x1b[2K\x9b2KOK    dedicated HAProxy service active`) {
			t.Errorf("%s is missing the escaped guest output: %q", name, out)
		}
	}
	want := "FAIL  summary of failed checks: dedicated HAProxy service active\n"
	if !strings.HasSuffix(stderr.String(), want) {
		t.Errorf("stderr does not end with %q:\n%s", want, stderr)
	}
}
