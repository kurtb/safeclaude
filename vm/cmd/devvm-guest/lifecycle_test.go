package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuestUpgradeKeepsInstalledDockerFamily(t *testing.T) {
	for _, tt := range []struct {
		name, installed, aptArgs string
	}{
		{"Ubuntu packages", "docker.io", "docker.io"},
		{"Docker packages", "docker-ce|docker-ce-cli|containerd.io|docker-buildx-plugin|docker-compose-plugin", "docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin"},
		{"no Docker packages", "nothing", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			g.euid = 0
			stub(t, g, "dpkg-query", `
test "$1" = -W
test "$2" = '-f=${db:Status-Status}'
case "$3" in
  `+tt.installed+`) printf installed ;;
  docker-compose-plugin) printf config-files ;;
  *) exit 1 ;;
esac`)
			stub(t, g, "apt-get", `printf '%s %s\n' "$DEBIAN_FRONTEND" "$*" >>"$HOME/calls"`)
			stub(t, g, "su", `printf '%s\n' "$*" >>"$HOME/calls"`)
			if err := g.dispatch(t.Context(), []string{"upgrade"}); err != nil {
				t.Fatal(err)
			}
			want := "- dev -s /bin/bash -c exec \"$@\" -- devvm-login /usr/local/bin/devvm-guest update-claude\n"
			if tt.aptArgs != "" {
				want = "noninteractive install -y --only-upgrade " + tt.aptArgs + "\n" + want
			}
			if got := read(t, filepath.Join(g.home, "calls")); got != want {
				t.Fatalf("calls = %q; want %q", got, want)
			}
		})
	}
}

func TestGuestUpgradeStopsBeforeClaudeOnAPTFailure(t *testing.T) {
	g, _, _ := sampleGuest(t)
	g.euid = 0
	stub(t, g, "dpkg-query", "printf installed")
	stub(t, g, "apt-get", "exit 42")
	stub(t, g, "su", "exit 43")
	var exit *exec.ExitError
	if err := g.upgrade(t.Context()); !errors.As(err, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("upgrade error = %v; want exit 42", err)
	}
}

func TestGuestSanitizeImage(t *testing.T) {
	g, _, _ := sampleGuest(t)
	g.euid = 0
	root := t.TempDir()
	g = g.withEnv("IMAGE_ROOT=" + root)
	stub(t, g, "systemctl", `test -f "$IMAGE_ROOT/etc/ssh/ssh_host_rsa_key"; printf 'systemctl %s\n' "$*" >>"$HOME/calls"`)
	stub(t, g, "apt-get", `test ! -e "$IMAGE_ROOT/var/lib/docker"; printf 'apt-get %s\n' "$*" >>"$HOME/calls"`)
	stub(t, g, "cloud-init", `test ! -e "$IMAGE_ROOT/var/lib/apt/lists/archive"; printf 'cloud-init %s\n' "$*" >>"$HOME/calls"`)
	stub(t, g, "sync", `printf 'sync\n' >>"$HOME/calls"`)
	stub(t, g, "fstrim", `printf 'fstrim %s\n' "$*" >>"$HOME/calls"`)
	removed := []string{
		"var/lib/docker/data", "var/lib/containerd/data", "etc/docker/key.json",
		"var/lib/dbus/machine-id", "var/lib/systemd/random-seed", "etc/ssh/ssh_host_rsa_key",
		"etc/ssh/ssh_host_rsa_key.pub", "root/.bash_history", "home/dev/.bash_history",
		"var/lib/apt/lists/archive", "var/lib/apt/lists/partial/archive",
	}
	kept := []string{"etc/ssh/sshd_config", "etc/machine-id", "var/lib/apt/lists/.keep"}
	for _, file := range append(removed, kept...) {
		put(t, filepath.Join(root, file), "fixture", 0600)
	}
	if err := g.sanitizeImage(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	for _, file := range removed {
		if _, err := os.Lstat(filepath.Join(root, file)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists: %v", file, err)
		}
	}
	for _, file := range kept {
		if got := read(t, filepath.Join(root, file)); got != "fixture" {
			t.Errorf("%s changed: %q", file, got)
		}
	}
	want := "systemctl stop docker.socket docker.service containerd.service systemd-random-seed.service\n" +
		"apt-get clean\ncloud-init clean --logs --seed --machine-id\nsync\nfstrim --quiet-unsupported " + root + "\n"
	if got := read(t, filepath.Join(g.home, "calls")); got != want {
		t.Fatalf("calls = %q; want %q", got, want)
	}
}

func TestGuestLifecycleRequiresRoot(t *testing.T) {
	g, _, _ := sampleGuest(t)
	for _, verb := range []string{"upgrade", "sanitize-image"} {
		if err := g.dispatch(t.Context(), []string{verb}); err == nil || !strings.Contains(err.Error(), "requires root") {
			t.Errorf("%s returned %v; want a root requirement", verb, err)
		}
	}
}
