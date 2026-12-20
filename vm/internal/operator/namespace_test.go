package operator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// run.sh supplies a built CLI and private /run, /etc and /usr/local/lib.
func TestDriverNamespace(t *testing.T) {
	cli := os.Getenv("DEVVM_TEST_CLI")
	if cli == "" {
		t.Skip("run via vm/test/run.sh")
	}
	for _, path := range []string{"/run/test-rules", "/run/test-systemctl"} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir("/run")
	t.Run("proxy usage", func(t *testing.T) { testProxyUsage(t, installedHost) })
	t.Run("lifecycle", func(t *testing.T) { testLifecycle(t, cli) })
}

func testProxyUsage(t *testing.T, host hostState) {
	bin := mockPath(t)
	put(t, filepath.Join(bin, "incus"), `#!/bin/sh
[ "$*" = 'network get devvmbr0 ipv4.address' ] || exit 1
echo 10.63.0.1/24
`, 0o700)
	put(t, filepath.Join(bin, "sudo"), `#!/bin/sh
[ "$*" = '-n /usr/bin/python3 -IB /usr/local/lib/devvm/lib/host-proxy-usage.py 10.63.0.1/24' ] || exit 23
if [ -n "$TEST_SUDO_ERROR" ]; then
    echo 'sudo: a password is required' >&2
    exit 1
fi
echo 'INFO  proxy connections in accepting worker: 0/256 active on 10.63.0.0/24'
`, 0o700)
	check := func(bridge string, wants ...string) {
		t.Helper()
		var out strings.Builder
		c := commands{host: host, stdout: &out}
		c.reportProxyUsage(t.Context(), bridge)
		for _, want := range wants {
			if !strings.Contains(out.String(), want) {
				t.Errorf("missing %q in %q", want, out.String())
			}
		}
	}
	check("dvmp-1234abcd", "unavailable (no stats socket; after a host upgrade, run devvm allow --refresh)")
	check("devvmbr0", "legacy; quota shared by all VMs on this bridge", "no stats socket")
	if err := os.MkdirAll(host.proxyRun, 0o700); err != nil {
		t.Fatal(err)
	}
	socket, err := net.Listen("unix", host.proxyRun+"/usage.sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := socket.Close(); err != nil {
			t.Error(err)
		}
	})
	check("dvmp-1234abcd", "could not read bridge IPv4 subnet")
	t.Setenv("TEST_SUDO_ERROR", "")
	check("devvmbr0", "0/256 active on 10.63.0.0/24 for devvmbr0 (legacy;")
	t.Setenv("TEST_SUDO_ERROR", "yes")
	check("devvmbr0", "unavailable (sudo: a password is required)")
}

func testLifecycle(t *testing.T, cli string) {
	write := func(path, value string) { t.Helper(); put(t, path, value, 0o600) }
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	remove := func(path string) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	run := func(status int, diagnostic string, args ...string) string {
		t.Helper()
		write("incus-calls", "")
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, cli, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		calls := read("incus-calls")
		code := 0
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() < 0 {
				t.Fatalf("devvm %v: %v", args, err)
			}
			code = exit.ExitCode()
		}
		statusOK := code == status || status < 0 && code != 0
		if !statusOK || ctx.Err() != nil || !strings.Contains(stderr.String(), diagnostic) {
			t.Fatalf("devvm %v: %v, stderr=%q; want status %d and %q; calls:\n%s", args, err, &stderr, status, diagnostic, calls)
		}
		return calls
	}
	match := func(calls, pattern string, want bool) {
		t.Helper()
		if regexp.MustCompile("(?m)"+pattern).MatchString(calls) != want {
			t.Fatalf("want match %q = %t; calls:\n%s", pattern, want, calls)
		}
	}
	up := func(name string) string { t.Helper(); return run(0, "", "up", "--name", name) }
	rm := func(name string) string { t.Helper(); return run(0, "", "rm", "--name", name) }
	refuseStart := func(diagnostic string) string {
		t.Helper()
		calls := run(-1, diagnostic, "up", "--name", "driver")
		match(calls, "^start ", false)
		return calls
	}
	write("extra-device", "{}")
	write("extra-config", "{}")
	write("fail-apply", "")
	calls := refuseStart("")
	match(calls, `^network create dvmp-.*ipv4.nat=false ipv4.firewall=false ipv6.address=none dns.mode=none`, true)
	match(calls, `^init images:ubuntu/24\.04/cloud .* --vm .*boot.autostart=false --network dvmp-`, true)
	match(calls, `^server=/installed-only\.test/1\.1\.1\.1$`, true)
	match(calls, "^apply installed egress$", true)
	remove("fail-apply")
	for _, device := range []string{"disk", "nic"} {
		write("extra-device", fmt.Sprintf(`{"inherited":{"type":%q}}`, device))
		refuseStart("")
	}
	write("extra-device", "{}")
	for _, key := range []string{"raw.qemu", "raw.qemu.conf", "raw.qemu.scriptlet", "raw.apparmor"} {
		write("extra-config", fmt.Sprintf(`{%q:"inherited"}`, key))
		refuseStart(key)
	}
	for _, config := range []string{"null", `"missing"`} {
		write("extra-config", config)
		refuseStart("could not read the effective config")
	}
	write("extra-config", `{"user.note":"benign","cloud-init.user-data":"#cloud-config","security.secureboot":"true"}`)
	calls = up("driver")
	name := read("name")
	match(calls, `(?s)^apply installed egress$.*^start `+name+"$", true)
	run(0, "", "shell", "--name", "driver")
	match(run(0, "", "stop", "--name", "driver"), "^stop "+name+"$", true)
	match(rm("driver"), "^delete -f "+name+"$", true)
	if _, err := os.Lstat(read("net")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("network not removed: %v", err)
	}

	const alias = "safeclaude-base-ubuntu-24.04-v1"
	fingerprint := fmt.Sprintf("%064d", 1)
	image := fmt.Sprintf(`[{"type":"virtual-machine","public":false,"fingerprint":%q,"aliases":[{"name":%q}],"properties":{"devvm.base":%q}}]`, fingerprint, alias, alias)
	write("base-image", image)
	calls = up("prepared")
	match(calls, "^init local:"+fingerprint+" ", true)
	match(calls, "cloud-init status --wait", true)
	write("fail-cloud-init", "")
	run(2, "cloud-init did not finish cleanly", "up", "--name", "prepared")
	remove("fail-cloud-init")
	match(up("prepared"), "^(init |image list )", false)
	rm("prepared")

	const cloud = `images:ubuntu/24\.04/cloud`
	for _, tc := range []struct{ disk, image string }{
		{"9GiB", cloud}, {"10GB", cloud}, {"10240MiB", "local:" + fingerprint},
	} {
		t.Setenv("DEVVM_DISK", tc.disk)
		match(up("disk"), "^init "+tc.image+" .*root,size="+tc.disk, true)
		rm("disk")
	}
	t.Setenv("DEVVM_DISK", "")
	write("fail-image-list", "")
	match(up("image-list-error"), "^init "+cloud+" ", true)
	rm("image-list-error")
	remove("fail-image-list")
	write("base-image", strings.Replace(image, "false", "true", 1))
	match(up("public-image"), "^init "+cloud+" ", true)
	rm("public-image")
	match(run(-1, "", "rebuild-image", "--name", "prepared"), "^(publish |query )", false)
	match(run(-1, "", "rebuild-image"), "^(publish |query )", false)
}
