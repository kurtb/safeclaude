package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kurtb/safeclaude/internal/incus"
)

const testNet = "dvmp-0123abcd"

// fakeIncus keeps one instance and its networks as files under $INCUS_TEST_STATE.
const fakeIncus = `
state=$INCUS_TEST_STATE
case "$1 $2" in
  'network show') test -e "$state/net-$3" ;;
  'network create')
    touch "$state/net-$3"
    for option in "$@"; do
      case $option in user.devvm.owner=*) echo "${option#*=}" > "$state/owner" ;; esac
    done ;;
  'network set') ;;
  'network get') cat "$state/owner" ;;
  'network delete') rm "$state/net-$3" ;;
  'network list') cat "$state/networks" ;;
  'remote get-default') echo "${INCUS_TEST_REMOTE:-other}" ;;
  'config device')
    case "$3" in
      get) cat "$state/nic" ;;
      set) echo "${6#network=}" > "$state/nic" ;;
    esac ;;
  'snapshot show') test -e "$state/snapshot-$4" ;;
  'snapshot restore') ;;
  'file push') cat > "$state/pushed" ;;
  'image list') echo '[]' ;;
  'image alias') ;;
  'profile device') echo default ;;
  'publish '*) echo "Instance published with fingerprint: $INCUS_TEST_FINGERPRINT" ;;
  'info '*) test -e "$state/vm" ;;
  'init '*)
    echo Stopped > "$state/vm"
    while [ "$1" != --network ]; do shift; done
    echo "$2" > "$state/nic" ;;
  'list '*)
    printf '[{"name":"%s","status":"%s","config":{"image.devvm.base":"%s"},"expanded_config":{%s},"expanded_devices":{"eth0":{"type":"nic","network":"%s"},"root":{"type":"disk","path":"/","pool":"default"}%s}}]\n' \
      "$2" "$(cat "$state/vm")" "$INCUS_TEST_BASE" "${INCUS_TEST_CONFIG-}" "$(cat "$state/nic")" "${INCUS_TEST_DEVICE-}" ;;
  'start '*) echo Running > "$state/vm" ;;
  'stop '*) echo Stopped > "$state/vm" ;;
  'delete '*) rm "$state/vm" ;;
  'exec '*)
    case "$*" in
      *'-- true') test "$(cat "$state/vm")" = Running ;;
      *'-- id -u dev') exit "${INCUS_TEST_DEV-1}" ;;
      *'is-system-running --wait') echo "${INCUS_TEST_BOOT-running}" ;;
      *'devvm-guest setup') test ! -e "$state/fail-setup" ;;
      *) exit 0 ;;
    esac ;;
  *) exit 2 ;;
esac
`

// testHost builds the files install-host.sh would manage, owned by the test's
// user, and a driver whose Incus, sudo and egress command are all stand-ins.
func testHost(t *testing.T) (d driver, state string, calls func() string, stderr *bytes.Buffer) {
	t.Helper()
	return testHostWithIncus(t, "")
}

// The override can handle individual calls before falling through to fakeIncus.
func testHostWithIncus(t *testing.T, override string) (d driver, state string, calls func() string, stderr *bytes.Buffer) {
	t.Helper()
	path, calls := stubIncus(t, override+"\n"+fakeIncus)
	state = t.TempDir()
	t.Setenv("INCUS_TEST_STATE", state)
	writeFile(t, filepath.Join(filepath.Dir(path), "sudo"), "#!/bin/sh\nexec \"$@\"\n", 0o755)

	host := HostFiles{Dir: t.TempDir(), Etc: t.TempDir(), Owner: uint32(os.Getuid())}
	for _, dir := range []string{host.Dir, host.Etc} {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(host.Dir, "allowlist.conf"), "base.test\n", 0o644)
	writeFile(t, filepath.Join(host.Dir, "devvm-host-network"),
		"#!/bin/sh\necho \"egress $*\" >> \"$INCUS_TEST_LOG\"\ntest ! -e \"$INCUS_TEST_STATE/fail-egress\"\n", 0o755)

	vmDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(host.Dir, "sizing.lock"), 0o750); err != nil {
		t.Fatal(err)
	}
	oldCheck := checkService
	t.Cleanup(func() { checkService = oldCheck })
	checkService = func(context.Context) error {
		if _, err := os.Stat(filepath.Join(state, "fail-dnsmasq")); err == nil {
			return errors.New("FAIL dnsmasq: active")
		}
		return nil
	}
	writeFile(t, filepath.Join(vmDir, "devvm-guest"), "guest binary", 0o755)

	stderr = new(bytes.Buffer)
	d = driver{cli: incus.New(path), host: host, name: testVM, vmDir: vmDir, stdout: io.Discard, stderr: stderr}
	return d, state, calls, stderr
}

func runOnHost(t *testing.T, d driver, verb string, args ...string) error {
	t.Helper()
	prev := Installed
	Installed = d.host
	defer func() { Installed = prev }()
	return Run(t.Context(), append([]string{verb, d.name, d.repo, d.vmDir}, args...), d.stdin, d.stdout, d.stderr)
}

func touch(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		writeFile(t, filepath.Join(dir, name), "", 0o644)
	}
}

// index returns where want first appears as a whole call, or -1.
func index(calls, want string) int {
	return strings.Index("\n"+calls, "\n"+want)
}

func TestDNSConfig(t *testing.T) {
	const safe = 0o644
	for _, tt := range []struct {
		name    string
		prepare func(t *testing.T, host *HostFiles)
		want    string
		failure string
	}{
		{name: "base list only", want: "no-resolv\nserver=/base.test/1.1.1.1"},
		{
			name: "extras follow the base list",
			prepare: func(t *testing.T, host *HostFiles) {
				writeFile(t, filepath.Join(host.Etc, "allowlist.local"), "extra.test\n", safe)
			},
			want: "no-resolv\nserver=/base.test/1.1.1.1\nserver=/extra.test/1.1.1.1",
		},
		{
			name:    "upstream override",
			prepare: func(t *testing.T, _ *HostFiles) { t.Setenv("DEVVM_DNS_UPSTREAM", "192.0.2.53") },
			want:    "no-resolv\nserver=/base.test/192.0.2.53",
		},
		{
			name: "parser rejects the list",
			prepare: func(t *testing.T, host *HostFiles) {
				writeFile(t, filepath.Join(host.Etc, "allowlist.local"), "*.bad\n", safe)
			},
			failure: "not a plain host name",
		},
		{
			name: "cannot stat extras",
			prepare: func(t *testing.T, host *HostFiles) {
				host.Etc = filepath.Join(host.Dir, "allowlist.conf")
			},
			failure: "check installed allowlist extras",
		},
		{
			name: "writable base",
			prepare: func(t *testing.T, host *HostFiles) {
				if err := os.Chmod(filepath.Join(host.Dir, "allowlist.conf"), 0o666); err != nil {
					t.Fatal(err)
				}
			},
			failure: "missing or unsafe installed allowlist files",
		},
		{
			name: "symlinked base",
			prepare: func(t *testing.T, host *HostFiles) {
				parser := filepath.Join(host.Dir, "allowlist.conf")
				if err := os.Rename(parser, parser+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(parser+".real", parser); err != nil {
					t.Fatal(err)
				}
			},
			failure: "missing or unsafe installed allowlist files",
		},
		{
			name:    "base owned by another user",
			prepare: func(_ *testing.T, host *HostFiles) { host.Owner++ },
			failure: "missing or unsafe installed allowlist files",
		},
		{
			name: "missing base list",
			prepare: func(t *testing.T, host *HostFiles) {
				if err := os.Remove(filepath.Join(host.Dir, "allowlist.conf")); err != nil {
					t.Fatal(err)
				}
			},
			failure: "missing or unsafe installed allowlist files",
		},
		{
			name: "base list is a directory",
			prepare: func(t *testing.T, host *HostFiles) {
				base := filepath.Join(host.Dir, "allowlist.conf")
				if err := os.Remove(base); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(base, 0o755); err != nil {
					t.Fatal(err)
				}
			},
			failure: "missing or unsafe installed allowlist files",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, _, calls, _ := testHost(t)
			writeFile(t, filepath.Join(filepath.Dir(d.cli.Path()), "sudo"),
				"#!/bin/sh\necho sudo >> \"$INCUS_TEST_LOG\"\nexit 1\n", 0o755)
			if tt.prepare != nil {
				tt.prepare(t, &d.host)
			}
			got, err := d.host.DNSConfig(t.Context(), io.Discard)
			if log := calls(); log != "" {
				t.Errorf("unexpected command during direct DNS read: %s", log)
			}
			if tt.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tt.failure) || got != "" {
					t.Fatalf("DNSConfig() = %q, %v; want error %q and no config", got, err, tt.failure)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("DNSConfig() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}

	t.Run("canceled", func(t *testing.T) {
		d, _, _, _ := testHost(t)
		cause := errors.New("operator interrupt")
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(cause)
		if _, err := d.host.DNSConfig(ctx, io.Discard); !errors.Is(err, cause) {
			t.Errorf("DNSConfig() error = %v, want the cancellation cause", err)
		}
	})

	t.Run("unreadable extras use sudo with the installed parser", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read a mode-000 file")
		}
		d, _, calls, _ := testHost(t)
		extra := filepath.Join(d.host.Etc, "allowlist.local")
		writeFile(t, extra, "private.test", 0)
		writeFile(t, filepath.Join(filepath.Dir(d.cli.Path()), "sudo"), `#!/bin/sh
echo "$*" >> "$INCUS_TEST_LOG"
echo rendered
`, 0o755)
		raw, err := d.rawDNS(t.Context())
		want := filepath.Join(d.host.Dir, "devvm-host-network") + " dns 1.1.1.1\n"
		if err != nil || raw != "rendered" || calls() != want {
			t.Errorf("rawDNS() = %q, %v, command %q, want %q", raw, err, calls(), want)
		}
		writeFile(t, filepath.Join(filepath.Dir(d.cli.Path()), "sudo"), "#!/bin/sh\nexit 1\n", 0o755)
		if raw, err := d.rawDNS(t.Context()); err == nil || raw != "" || !strings.Contains(err.Error(), "exit status 1") {
			t.Errorf("sudo failure: %q, %v", raw, err)
		}
	})
}

func TestEnsureStartsOnlyBehindEnforcement(t *testing.T) {
	for _, tt := range []struct {
		name    string
		prepare func(t *testing.T, state string)
		failure string
	}{
		{name: "new VM"},
		{
			name:    "egress apply fails",
			prepare: func(t *testing.T, state string) { touch(t, state, "fail-egress") },
			failure: "exit status 1",
		},
		{
			name:    "standalone dnsmasq is active",
			prepare: func(t *testing.T, state string) { touch(t, state, "fail-dnsmasq") },
			failure: ErrDNSMasq.Error(),
		},
		{
			name: "inherited device",
			prepare: func(t *testing.T, _ string) {
				t.Setenv("INCUS_TEST_DEVICE", `,"shared":{"type":"disk","source":"/home"}`)
			},
			failure: "expected one managed root disk and only the project NIC on " + testNet,
		},
		{
			name:    "raw config",
			prepare: func(t *testing.T, _ string) { t.Setenv("INCUS_TEST_CONFIG", `"raw.qemu":"-nic user"`) },
			failure: "raw Incus config devvm cannot check: raw.qemu",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, state, calls, _ := testHost(t)
			if tt.prepare != nil {
				tt.prepare(t, state)
			}
			err := runOnHost(t, d, "ensure")
			log := calls()
			if tt.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tt.failure) {
					t.Fatalf("ensure() = %v, want %q", err, tt.failure)
				}
				if index(log, "start ") >= 0 {
					t.Errorf("started a VM that failed its checks:\n%s", log)
				}
				return
			}
			if err != nil {
				t.Fatalf("ensure() = %v\n%s", err, log)
			}
			create, egress, start := index(log, "init "), index(log, "egress apply"), index(log, "start "+testVM)
			if create < 0 || egress < create || start < egress {
				t.Errorf("want create, then egress, then start:\n%s", log)
			}
			for _, want := range []string{
				"network create " + testNet + " ipv4.address=auto ipv4.nat=false ipv4.firewall=false ipv6.address=none dns.mode=none user.devvm.owner=" + testVM,
				"boot.autostart=false --network " + testNet,
			} {
				if !strings.Contains(log, want) {
					t.Errorf("missing %q in:\n%s", want, log)
				}
			}
		})
	}
}

func TestEnsureLeavesARunningVMAlone(t *testing.T) {
	d, _, calls, stderr := testHost(t)
	if err := d.ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "is a bare VM (root shell)") {
		t.Errorf("missing bare VM note: %q", stderr)
	}
	before := calls()
	if err := d.ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	again := strings.TrimPrefix(calls(), before)
	if index(again, "init ") >= 0 || index(again, "start ") >= 0 {
		t.Errorf("recreated or restarted a running VM:\n%s", again)
	}
	if index(again, "egress apply") < 0 {
		t.Errorf("did not reapply egress for a running VM:\n%s", again)
	}
}

func TestUpWaitsForBaseAndRetriesOnSameVM(t *testing.T) {
	d, state, calls, _ := testHostWithIncus(t, `
case "$*" in
  *'cloud-init status --wait') test ! -e "$INCUS_TEST_STATE/booting"; exit $? ;;
  *'-- su - dev') cat; exit 17 ;;
esac`)
	t.Setenv("INCUS_TEST_BASE", baseAlias)
	t.Setenv("INCUS_TEST_DEV", "0")
	touch(t, state, "booting")
	d.stdin = strings.NewReader("shell input")
	var out bytes.Buffer
	d.stdout = &out
	err := runOnHost(t, d, "up")
	if err == nil || !strings.Contains(err.Error(), "cloud-init did not finish cleanly") {
		t.Fatalf("up during boot = %v", err)
	}
	before := calls()
	if strings.Contains(before, "su - dev") {
		t.Fatalf("opened shell before cloud-init finished:\n%s", before)
	}
	if err := os.Remove(filepath.Join(state, "booting")); err != nil {
		t.Fatal(err)
	}
	err = runOnHost(t, d, "up")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 17 || !strings.HasSuffix(out.String(), "shell input") {
		t.Fatalf("up retry = %v, stdout = %q", err, &out)
	}
	retry := strings.TrimPrefix(calls(), before)
	wait := strings.Index(retry, "cloud-init status --wait")
	if index(retry, "init ") >= 0 || index(retry, "start ") >= 0 || wait < 0 || strings.Index(retry, "su - dev") < wait {
		t.Errorf("want another boot check and shell on existing VM:\n%s", retry)
	}
}

func TestUpFailures(t *testing.T) {
	for _, tt := range []struct {
		name, override, failure, forbidden string
	}{
		{"init", `if [ "$1" = init ]; then exit 5; fi`, "incus init: exit status 5", "config device get"},
		{"NIC lookup", `if [ "$1" = config ]; then exit 6; fi`, "incus config: exit status 6", "egress apply"},
		{"device check", `if [ "$1" = list ]; then exit 7; fi`, "incus list: exit status 7", "egress apply"},
		{"status after egress", `if [ "$1" = list ] && grep -q '^egress apply' "$INCUS_TEST_LOG"; then exit 8; fi`,
			"incus list: exit status 8", "start "},
		{"start", `if [ "$1" = start ]; then exit 9; fi`, "incus start: exit status 9", "exec "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, _, calls, _ := testHostWithIncus(t, tt.override)
			err := runOnHost(t, d, "up")
			if err == nil || !strings.Contains(err.Error(), tt.failure) || index(calls(), tt.forbidden) >= 0 {
				t.Fatalf("up = %v, want %q before %q:\n%s", err, tt.failure, tt.forbidden, calls())
			}
		})
	}
}

func TestEnsureProjectNIC(t *testing.T) {
	for _, tt := range []struct {
		name, nic, status string
		failure           string
		migrated          bool
	}{
		{name: "already on the project bridge", nic: testNet, status: "Running"},
		{name: "unexpected bridge", nic: "incusbr0", status: "Stopped", failure: "unexpected eth0 network 'incusbr0'"},
		{name: "legacy bridge while running", nic: legacyNet, status: "Running", failure: "stop " + testVM + " once with devvm stop"},
		{name: "legacy bridge while stopped", nic: legacyNet, status: "Stopped", migrated: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, state, _, _ := testHost(t)
			writeFile(t, filepath.Join(state, "nic"), tt.nic+"\n", 0o644)
			writeFile(t, filepath.Join(state, "vm"), tt.status+"\n", 0o644)
			err := d.ensureProjectNIC(t.Context(), testNet)
			if tt.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tt.failure) {
					t.Fatalf("ensureProjectNIC() = %v, want %q", err, tt.failure)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			nic, err := os.ReadFile(filepath.Join(state, "nic"))
			if err != nil {
				t.Fatal(err)
			}
			want := tt.nic
			if tt.migrated {
				want = testNet
			}
			if got := strings.TrimSpace(string(nic)); got != want {
				t.Errorf("eth0 network = %q, want %q", got, want)
			}
		})
	}
	t.Run("unknown VM state blocks migration", func(t *testing.T) {
		d, state, calls, _ := testHostWithIncus(t, `if [ "$1" = list ]; then exit 7; fi`)
		writeFile(t, filepath.Join(state, "nic"), legacyNet, 0o644)
		err := d.ensureProjectNIC(t.Context(), testNet)
		if err == nil || !strings.Contains(err.Error(), "incus list: exit status 7") || index(calls(), "config device set") >= 0 {
			t.Errorf("migration error = %v, calls:\n%s", err, calls())
		}
	})
}

func TestProjectNetworkOwnership(t *testing.T) {
	t.Run("concurrent creation still checks ownership", func(t *testing.T) {
		d, _, calls, _ := testHostWithIncus(t, `
if [ "$1 $2" = "network create" ]; then
  touch "$INCUS_TEST_STATE/net-$3"
  echo devvm-other-0123abcd > "$INCUS_TEST_STATE/owner"
  exit 1
fi`)
		err := d.ensureProjectNetwork(t.Context(), testNet)
		if err == nil || !strings.Contains(err.Error(), "owned by another project") || index(calls(), "network set ") >= 0 {
			t.Errorf("network error = %v, calls:\n%s", err, calls())
		}
	})
	t.Run("refuses a bridge owned by another project", func(t *testing.T) {
		d, state, calls, _ := testHost(t)
		touch(t, state, "net-"+testNet)
		writeFile(t, filepath.Join(state, "owner"), "devvm-other-0123abcd\n", 0o644)
		err := d.ensureProjectNetwork(t.Context(), testNet)
		if err == nil || !strings.Contains(err.Error(), "owned by another project") {
			t.Fatalf("ensureProjectNetwork() = %v, want ownership refusal", err)
		}
		if index(calls(), "network set ") >= 0 {
			t.Errorf("changed DNS on another project's bridge:\n%s", calls())
		}
	})
	t.Run("refreshes DNS on its own bridge", func(t *testing.T) {
		d, state, calls, _ := testHost(t)
		touch(t, state, "net-"+testNet)
		writeFile(t, filepath.Join(state, "owner"), testVM+"\n", 0o644)
		if err := d.ensureProjectNetwork(t.Context(), testNet); err != nil {
			t.Fatal(err)
		}
		log := calls()
		if index(log, "network create ") >= 0 || index(log, "network set "+testNet+" raw.dnsmasq=no-resolv") < 0 {
			t.Errorf("want DNS set without recreating the bridge:\n%s", log)
		}
	})
}

func TestPrepareNetworkFailures(t *testing.T) {
	for _, tt := range []struct {
		name, instance, override, failure string
	}{
		{"invalid name", "bad", "", "invalid project name"},
		{"create fails without a racing creator", testVM,
			`if [ "$1 $2 $3" = "network create dvmp-0123abcd" ]; then exit 6; fi`, "incus network: exit status 6"},
		{"owner unavailable", testVM,
			`if [ "$1 $2" = "network get" ]; then exit 7; fi`, "incus network: exit status 7"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, _, calls, _ := testHostWithIncus(t, tt.override)
			d.name = tt.instance
			_, err := d.prepare(t.Context(), true)
			log := calls()
			if err == nil || !strings.Contains(err.Error(), tt.failure) ||
				index(log, "network set dvmp-") >= 0 || index(log, "init ") >= 0 {
				t.Errorf("prepare() = %v, want %q before configuring project:\n%s", err, tt.failure, log)
			}
		})
	}
}

func TestDNSFailureStopsNetworkSetup(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		d, _, calls, _ := testHost(t)
		writeFile(t, filepath.Join(d.host.Dir, "allowlist.conf"), "*.bad", 0o644)
		err := d.ensureLegacyNetwork(t.Context())
		if err == nil || !strings.Contains(err.Error(), "not a plain host name") || calls() != "" {
			t.Errorf("expected allowlist error before calling Incus, got %v, calls:\n%s", err, calls())
		}
	})
	for _, verb := range []string{"up", "refresh", "rebuild-image"} {
		t.Run(verb, func(t *testing.T) {
			// After configuring the legacy bridge, simulate a concurrent policy edit.
			d, _, calls, _ := testHostWithIncus(t, `if [ "$1 $2" = "network set" ]; then echo '*.bad' > "$TEST_POLICY"; fi`)
			t.Setenv("TEST_POLICY", filepath.Join(d.host.Dir, "allowlist.conf"))
			t.Setenv("INCUS_TEST_REMOTE", "local")
			err := runOnHost(t, d, verb)
			if err == nil || !strings.Contains(err.Error(), "not a plain host name") {
				t.Fatalf("%s error = %v", verb, err)
			}
			log := calls()
			if index(log, "network set "+legacyNet) < 0 || index(log, "network list") >= 0 || index(log, "network create dvmp-") >= 0 {
				t.Errorf("expected only legacy network setup:\n%s", log)
			}
		})
	}
}

func TestRefreshFailures(t *testing.T) {
	for _, tt := range []struct {
		name, override, networks, failure string
	}{
		{"legacy creation", `if [ "$2" = create ]; then exit 6; fi`, "[]", "incus network: exit status 6"},
		{"list", `if [ "$2" = list ]; then exit 7; fi`, "", "incus network: exit status 7"},
		{"malformed output", "", "invalid", "read Incus networks"},
		{"set project DNS", `if [ "$2 $3" = "set dvmp-0123abcd" ]; then exit 8; fi`,
			`[{"name":"dvmp-0123abcd","config":{"user.devvm.owner":"devvm-lifecycle-0123abcd"}}]`, "incus network: exit status 8"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, state, calls, _ := testHostWithIncus(t, tt.override)
			writeFile(t, filepath.Join(state, "networks"), tt.networks, 0o644)
			err := d.refresh(t.Context())
			if err == nil || !strings.Contains(err.Error(), tt.failure) || index(calls(), "egress apply") >= 0 {
				t.Errorf("refresh() = %v, want %q before applying egress:\n%s", err, tt.failure, calls())
			}
		})
	}
}

func TestRefresh(t *testing.T) {
	d, state, calls, _ := testHost(t)
	writeFile(t, filepath.Join(state, "networks"), `[
		{"name":"dvmp-aaaaaaaa","config":{"user.devvm.owner":"devvm-a-aaaaaaaa"}},
		{"name":"dvmp-bbbbbbbb","config":{}},
		{"name":"dvmp-not-a-hash","config":{"user.devvm.owner":"devvm-x"}},
		{"name":"incusbr0","config":{"user.devvm.owner":"devvm-y"}}]`, 0o644)
	if err := runOnHost(t, d, "refresh"); err != nil {
		t.Fatal(err)
	}
	log := calls()
	for name, want := range map[string]bool{
		legacyNet: true, "dvmp-aaaaaaaa": true, "dvmp-bbbbbbbb": false, "dvmp-not-a-hash": false, "incusbr0": false,
	} {
		if got := index(log, "network set "+name+" raw.dnsmasq=") >= 0; got != want {
			t.Errorf("DNS set on %s = %t, want %t", name, got, want)
		}
	}
	if !strings.HasSuffix(log, "egress apply\n") {
		t.Errorf("want egress applied last:\n%s", log)
	}

	t.Run("egress command not installed", func(t *testing.T) {
		d, _, _, _ := testHost(t)
		if err := os.Remove(filepath.Join(d.host.Dir, "devvm-host-network")); err != nil {
			t.Fatal(err)
		}
		if err := d.applyEgress(t.Context()); err == nil || !strings.Contains(err.Error(), "host egress not installed") {
			t.Errorf("applyEgress() = %v, want install advice", err)
		}
	})
}

func TestRestore(t *testing.T) {
	for _, tt := range []struct {
		name, status, boot string
		snapshot           bool
		failure            string
		waits              bool
	}{
		{name: "missing snapshot", status: "Stopped", failure: "incus snapshot: exit status 1"},
		{name: "stopped VM", status: "Stopped", snapshot: true},
		{name: "running VM waits for boot", status: "Running", snapshot: true, waits: true},
		{name: "running VM that never boots", status: "Running", boot: "starting", snapshot: true, waits: true,
			failure: "guest boot did not finish after restore (state: starting)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, state, calls, _ := testHost(t)
			touch(t, state, "net-"+testNet, "net-"+legacyNet)
			writeFile(t, filepath.Join(state, "owner"), testVM+"\n", 0o644)
			writeFile(t, filepath.Join(state, "nic"), testNet+"\n", 0o644)
			writeFile(t, filepath.Join(state, "vm"), tt.status+"\n", 0o644)
			if tt.snapshot {
				touch(t, state, "snapshot-day-1")
			}
			if tt.boot != "" {
				t.Setenv("INCUS_TEST_BOOT", tt.boot)
			}
			err := runOnHost(t, d, "restore", "day-1")
			log := calls()
			if tt.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tt.failure) {
					t.Fatalf("restore() = %v, want %q", err, tt.failure)
				}
			} else if err != nil {
				t.Fatalf("restore() = %v\n%s", err, log)
			}
			if got := index(log, "snapshot restore "+testVM+" day-1 --diskonly") >= 0; got != tt.snapshot {
				t.Errorf("restored = %t, want %t:\n%s", got, tt.snapshot, log)
			}
			if got := strings.Contains(log, "is-system-running --wait"); got != tt.waits {
				t.Errorf("waited for boot = %t, want %t:\n%s", got, tt.waits, log)
			}
			if tt.snapshot && index(log, "egress apply") > index(log, "snapshot restore ") {
				t.Errorf("want enforcement checked before the disk is replaced:\n%s", log)
			}
		})
	}
}

func TestRestoreFailures(t *testing.T) {
	for _, tt := range []struct {
		name, override, failure, forbidden string
	}{
		{"preparation", `if [ "$1" = config ]; then exit 6; fi`, "incus config: exit status 6", "snapshot restore"},
		{"disk replacement", `if [ "$2" = restore ]; then exit 7; fi`, "incus snapshot: exit status 7", "exec "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, state, calls, _ := testHostWithIncus(t, tt.override)
			touch(t, state, "snapshot-day-1")
			writeFile(t, filepath.Join(state, "nic"), testNet, 0o644)
			writeFile(t, filepath.Join(state, "vm"), "Running", 0o644)
			err := d.restore(t.Context(), "day-1")
			if err == nil || !strings.Contains(err.Error(), tt.failure) || index(calls(), tt.forbidden) >= 0 {
				t.Fatalf("restore = %v, want %q before %q:\n%s", err, tt.failure, tt.forbidden, calls())
			}
		})
	}
}

func TestInterruptDuringRebuildDNS(t *testing.T) {
	for _, step := range []string{"dnsmasq", "private extras"} {
		t.Run(step, func(t *testing.T) {
			d, _, calls, stderr := testHost(t)
			t.Setenv("INCUS_TEST_REMOTE", "local")
			switch step {
			case "dnsmasq":
				checkService = func(ctx context.Context) error {
					if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
						t.Fatal(err)
					}
					<-ctx.Done()
					return ctx.Err()
				}
			case "private extras":
				if os.Geteuid() == 0 {
					t.Skip("root can read a mode-000 file")
				}
				writeFile(t, filepath.Join(d.host.Etc, "allowlist.local"), "private.test", 0)
				writeFile(t, filepath.Join(filepath.Dir(d.cli.Path()), "sudo"),
					"#!/bin/sh\nkill -INT \"$PPID\"\nexec sleep 5\n", 0o755)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			err := d.rebuildImage(ctx)
			var interrupted interruptError
			if !errors.As(err, &interrupted) || interrupted.ExitCode() != 130 {
				t.Fatalf("rebuild = %v, want SIGINT status 130", err)
			}
			if stderr.Len() != 0 || index(calls(), "network create ") >= 0 {
				t.Errorf("unexpected diagnostics or network changes: %s\n%s", stderr, calls())
			}
		})
	}
}

func TestInterruptDuringAgentProbe(t *testing.T) {
	for _, verb := range []string{"restore", "rebuild-image"} {
		t.Run(verb, func(t *testing.T) {
			d, state, calls, _ := testHostWithIncus(t, `
if [ "$1" = exec ] && [ "$4" = true ]; then
  kill -TERM "$PPID"
  exec sleep 5
fi`)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var err error
			switch verb {
			case "restore":
				touch(t, state, "snapshot-day-1")
				writeFile(t, filepath.Join(state, "nic"), testNet, 0o644)
				writeFile(t, filepath.Join(state, "vm"), "Running", 0o644)
				ctx, stop := operationContext(ctx, "restore")
				defer stop()
				err = d.restore(ctx, "day-1")
			case "rebuild-image":
				t.Setenv("INCUS_TEST_REMOTE", "local")
				err = d.rebuildImage(ctx)
			}
			var interrupted interruptError
			if !errors.As(err, &interrupted) || interrupted.ExitCode() != 128+int(syscall.SIGTERM) {
				t.Fatalf("%s = %v, want SIGTERM status", verb, err)
			}
			log := calls()
			if strings.Contains(log, "is-system-running") || index(log, "publish ") >= 0 {
				t.Errorf("continued after interrupt:\n%s", log)
			}
			if verb == "rebuild-image" && (index(log, "delete -f ") < 0 || index(log, "network delete dvmp-") < 0) {
				t.Errorf("missing builder cleanup:\n%s", log)
			}
		})
	}
}

func TestUpgrade(t *testing.T) {
	prepare := func(t *testing.T) (driver, string, func() string) {
		t.Helper()
		d, state, calls, _ := testHost(t)
		touch(t, state, "net-"+testNet, "net-"+legacyNet)
		writeFile(t, filepath.Join(state, "owner"), testVM+"\n", 0o644)
		writeFile(t, filepath.Join(state, "nic"), testNet+"\n", 0o644)
		writeFile(t, filepath.Join(state, "vm"), "Stopped\n", 0o644)
		return d, state, calls
	}
	t.Run("stages the release binary and upgrades", func(t *testing.T) {
		d, state, calls := prepare(t)
		if err := runOnHost(t, d, "upgrade"); err != nil {
			t.Fatalf("upgrade() = %v\n%s", err, calls())
		}
		pushed, err := os.ReadFile(filepath.Join(state, "pushed"))
		if err != nil || string(pushed) != "guest binary" {
			t.Errorf("pushed binary = %q, %v", pushed, err)
		}
		log := calls()
		start, setup, upgrade := index(log, "start "+testVM), strings.Index(log, "/devvm-guest setup"), strings.Index(log, "/usr/local/bin/devvm-guest upgrade")
		if start < 0 || setup < start || upgrade < setup {
			t.Errorf("want start, then staged setup, then installed upgrade:\n%s", log)
		}
		if !strings.Contains(log, "-- rm -rf -- /usr/local/lib/devvm-setup-") {
			t.Errorf("staging directory was not removed:\n%s", log)
		}
	})
	t.Run("failed setup still removes the staged binary", func(t *testing.T) {
		d, state, calls := prepare(t)
		touch(t, state, "fail-setup")
		if err := d.upgrade(t.Context()); err == nil {
			t.Fatal("upgrade() succeeded after setup failed")
		}
		log := calls()
		if !strings.Contains(log, "-- rm -rf -- /usr/local/lib/devvm-setup-") || strings.Contains(log, "devvm-guest upgrade") {
			t.Errorf("want cleanup and no upgrade step:\n%s", log)
		}
	})
	t.Run("missing VM", func(t *testing.T) {
		d, state, calls := prepare(t)
		if err := os.Remove(filepath.Join(state, "vm")); err != nil {
			t.Fatal(err)
		}
		if err := d.upgrade(t.Context()); err == nil || index(calls(), "init ") >= 0 {
			t.Errorf("upgrade() = %v; must fail without creating a VM:\n%s", err, calls())
		}
	})
	t.Run("failed start leaves setup unstaged", func(t *testing.T) {
		d, state, calls := prepare(t)
		touch(t, state, "fail-egress")
		err := d.upgrade(t.Context())
		if err == nil || !strings.Contains(err.Error(), "exit status 1") || index(calls(), "exec ") >= 0 {
			t.Errorf("upgrade() = %v, want failure before staging:\n%s", err, calls())
		}
	})
	t.Run("missing release binary", func(t *testing.T) {
		d, _, calls := prepare(t)
		if err := os.Remove(filepath.Join(d.vmDir, "devvm-guest")); err != nil {
			t.Fatal(err)
		}
		err := d.upgrade(t.Context())
		if err == nil || !strings.Contains(err.Error(), "missing devvm-guest") || index(calls(), "start ") >= 0 {
			t.Errorf("upgrade() = %v; must fail before starting the VM:\n%s", err, calls())
		}
	})
}

func TestOpenGuestBinary(t *testing.T) {
	t.Run("stat failure", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "devvm-guest")
		if err := os.Symlink(path, path); err != nil {
			t.Fatal(err)
		}
		if _, err := openGuestBinary(dir); !errors.Is(err, syscall.ELOOP) {
			t.Errorf("openGuestBinary() = %v, want symlink loop", err)
		}
	})
	t.Run("unreadable release cannot fall back to bundle", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read a mode-000 file")
		}
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "devvm-guest"), "release", 0)
		if _, err := openGuestBinary(dir); !errors.Is(err, os.ErrPermission) {
			t.Errorf("openGuestBinary() = %v, want permission error", err)
		}
	})
	t.Run("refuses a directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "devvm-guest"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := openGuestBinary(dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("openGuestBinary() = %v, want refusal", err)
		}
	})
	t.Run("falls back to the bundle layout", func(t *testing.T) {
		dir := t.TempDir()
		bundled := filepath.Join(dir, "bin", "linux-"+runtime.GOARCH)
		if err := os.MkdirAll(bundled, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(bundled, "devvm"), "bundled", 0o755)
		f, err := openGuestBinary(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if data, err := io.ReadAll(f); err != nil || string(data) != "bundled" {
			t.Errorf("opened %q, %v", data, err)
		}
	})
}

func TestRebuildImageRefusals(t *testing.T) {
	for _, tt := range []struct {
		name, remote, images, pool, fail, failure string
	}{
		{name: "remote lookup failed", fail: "remote", failure: "incus remote: exit status 11"},
		{name: "non-local default remote", remote: "prod", failure: "requires the local Incus remote"},
		{
			name: "alias points at an unrelated image", remote: "local",
			images:  `[{"type":"container","fingerprint":"abc","public":false,"aliases":[{"name":"` + baseAlias + `"}]}]`,
			failure: "refusing to replace an unrelated image",
		},
		{
			name: "ambiguous alias", remote: "local",
			images:  `[{"aliases":[{"name":"` + baseAlias + `"}]},{"aliases":[{"name":"` + baseAlias + `"}]}]`,
			failure: "multiple Incus image entries",
		},
		{name: "unreadable image list", remote: "local", images: "not json", failure: "read Incus images"},
		{name: "profile lookup failed", remote: "local", images: "[]", fail: "profile", failure: "incus profile: exit status 11"},
		{name: "default profile without a root pool", remote: "local", images: "[]", failure: "needs a managed root storage pool"},
		{name: "missing guest binary", remote: "local", images: "[]", pool: "default", failure: "missing devvm-guest"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TEST_REMOTE", tt.remote)
			t.Setenv("TEST_IMAGES", tt.images)
			t.Setenv("TEST_POOL", tt.pool)
			t.Setenv("TEST_FAIL", tt.fail)
			path, calls := stubIncus(t, `
if [ "$1" = "$TEST_FAIL" ]; then exit 11; fi
case "$1" in
  remote) echo "$TEST_REMOTE" ;;
  image) echo "$TEST_IMAGES" ;;
  profile) echo "$TEST_POOL" ;;
  *) exit 2 ;;
esac`)
			d := driver{cli: incus.New(path), name: testVM, vmDir: t.TempDir(), stdout: io.Discard, stderr: io.Discard}
			err := d.rebuildImage(t.Context())
			if err == nil || !strings.Contains(err.Error(), tt.failure) {
				t.Fatalf("rebuildImage() = %v, want %q", err, tt.failure)
			}
			if log := calls(); index(log, "init ") >= 0 || index(log, "network create") >= 0 {
				t.Errorf("created builder resources before refusing:\n%s", log)
			}
		})
	}
}

func TestInvalidBuilderName(t *testing.T) {
	d, _, calls, _ := testHost(t)
	d.name = "dvmbase-build-invalid"
	err := d.buildOnBridge(t.Context(), "default", "", nil)
	if err == nil || !strings.Contains(err.Error(), "invalid project name") || calls() != "" {
		t.Errorf("buildOnBridge() = %v, want refusal before creating resources:\n%s", err, calls())
	}
}

func TestRebuildImage(t *testing.T) {
	fingerprint := strings.Repeat("ab", 32)
	for _, tt := range []struct {
		name      string
		prepare   func(t *testing.T, state string)
		override  string
		failure   string
		wantStart bool
		published bool
	}{
		{name: "publishes a sanitized builder", wantStart: true, published: true},
		{name: "failed guest setup publishes nothing", wantStart: true, failure: "incus exec: exit status 1",
			prepare: func(t *testing.T, state string) { touch(t, state, "fail-setup") }},
		{name: "failed egress apply never boots the builder", failure: "exit status 1",
			prepare: func(t *testing.T, state string) { touch(t, state, "fail-egress") }},
		{name: "legacy network failure", failure: "incus network: exit status 6",
			override: `if [ "$1 $2 $3" = "network create devvmbr0" ]; then exit 6; fi`},
		{name: "builder network creation failure", failure: "incus network: exit status 7",
			override: `case "$*" in "network create dvmp-"*) exit 7 ;; esac`},
		{name: "unexpected builder devices", failure: "expected one managed root disk",
			prepare: func(t *testing.T, _ string) {
				t.Setenv("INCUS_TEST_DEVICE", `,"extra":{"type":"nic"}`)
			}},
		{name: "dnsmasq became active before boot", failure: ErrDNSMasq.Error(),
			override: `if [ "$1" = init ]; then touch "$INCUS_TEST_STATE/fail-dnsmasq"; fi`},
		{name: "start failed", wantStart: true, failure: "incus start: exit status 8",
			override: `if [ "$1" = start ]; then exit 8; fi`},
		{name: "cloud-init failed", wantStart: true, failure: "cloud-init did not finish cleanly",
			override: `case "$*" in *"cloud-init status --wait") exit 9 ;; esac`},
		{name: "sanitization failed", wantStart: true, failure: "incus exec: exit status 10",
			override: `case "$*" in *"devvm-guest sanitize-image") exit 10 ;; esac`},
		{name: "stop failed", wantStart: true, failure: "incus stop: exit status 11",
			override: `if [ "$1" = stop ]; then exit 11; fi`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, state, calls, _ := testHostWithIncus(t, tt.override)
			t.Setenv("INCUS_TEST_REMOTE", "local")
			t.Setenv("INCUS_TEST_FINGERPRINT", fingerprint)
			if tt.prepare != nil {
				tt.prepare(t, state)
			}
			err := runOnHost(t, d, "rebuild-image")
			log := calls()
			if (err == nil) != tt.published {
				t.Fatalf("rebuildImage() = %v, want published = %t\n%s", err, tt.published, log)
			}
			if tt.failure != "" && !strings.Contains(err.Error(), tt.failure) {
				t.Fatalf("rebuildImage() = %v, want %q\n%s", err, tt.failure, log)
			}
			if !tt.published && index(log, "publish ") >= 0 {
				t.Errorf("published despite a failed build:\n%s", log)
			}
			if got := index(log, "image alias create local:"+baseAlias+" "+fingerprint) >= 0; got != tt.published {
				t.Errorf("alias created = %t, want %t:\n%s", got, tt.published, log)
			}
			if tt.published {
				sanitize, stop, publish := strings.Index(log, "devvm-guest sanitize-image"), index(log, "stop dvmbase-build-"), index(log, "publish dvmbase-build-")
				if sanitize < 0 || stop < sanitize || publish < stop {
					t.Errorf("want sanitize, then stop, then publish:\n%s", log)
				}
			}
			egress, start := index(log, "egress apply"), index(log, "start dvmbase-build-")
			if attemptedStart := start >= 0; attemptedStart != tt.wantStart || attemptedStart && (egress < 0 || egress > start) {
				t.Errorf("builder start attempted = %t, want %t and only behind applied egress:\n%s", attemptedStart, tt.wantStart, log)
			}
			// Whatever happened, the builder and its bridge are gone.
			left, err := filepath.Glob(filepath.Join(state, "*"))
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range left {
				if name := filepath.Base(path); name == "vm" || strings.HasPrefix(name, "net-dvmp-") {
					t.Errorf("builder resource %s left behind", name)
				}
			}
		})
	}
}

func TestWaitAgentStopsOnCancellation(t *testing.T) {
	path, _ := stubIncus(t, "exit 1")
	cause := errors.New("operator interrupt")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(cause)
	d := driver{cli: incus.New(path), name: testVM, stdout: io.Discard, stderr: io.Discard}
	if err := d.waitAgent(ctx); !errors.Is(err, cause) {
		t.Errorf("waitAgent() = %v, want the cancellation cause", err)
	}
}

func TestRunValidatesBeforeCallingIncus(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		failure string
	}{
		{"too few arguments", []string{"stop", testVM, ""}, "expected lifecycle verb"},
		{"empty instance name", []string{"stop", "", "", "."}, "expected lifecycle verb"},
		{"empty runtime directory", []string{"stop", testVM, "", ""}, "expected lifecycle verb"},
		{"snapshot label with a slash", []string{"snapshot", testVM, "", ".", "a/b"}, "missing or invalid snapshot label"},
		{"restore without a label", []string{"restore", testVM, "", "."}, "missing or invalid snapshot label"},
		{"extra argument", []string{"stop", testVM, "", ".", "now"}, "unexpected argument for stop: now"},
		{"unknown verb", []string{"reboot", testVM, "", "."}, "unknown lifecycle verb: reboot"},
		{"remove with a malformed name", []string{"rm", "devvm-nohash", "", "."}, "invalid project name"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, calls := stubIncus(t, "exit 0")
			err := Run(t.Context(), tt.args, nil, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.failure) {
				t.Fatalf("Run() = %v, want %q", err, tt.failure)
			}
			if log := calls(); log != "" {
				t.Errorf("called Incus for an invalid request:\n%s", log)
			}
		})
	}
	t.Run("Incus not installed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if err := Run(t.Context(), []string{"stop", testVM, "", "."}, nil, io.Discard, io.Discard); !errors.Is(err, incus.ErrNotInstalled) {
			t.Errorf("Run() = %v, want ErrNotInstalled", err)
		}
	})
}
