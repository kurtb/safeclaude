package guest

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

func TestGuestUpgradeReportsPackageProbeFailure(t *testing.T) {
	g, _, _ := sampleGuest(t)
	g.euid = 0
	stub(t, g, "dpkg-query", `echo "dpkg-query: database locked" >&2; exit 2`)
	stub(t, g, "apt-get", `echo "apt-get $*" >>"$HOME/calls"`)
	stub(t, g, "su", `echo "su $*" >>"$HOME/calls"`)
	err := g.upgrade(t.Context())
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.HasPrefix(err.Error(), "check installed package docker-ce: ") {
		t.Fatalf("upgrade error = %v; want the docker-ce probe failure with status 2", err)
	}
	if _, err := os.Stat(filepath.Join(g.home, "calls")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("upgrade continued after a failed package probe: %v", err)
	}
}

func TestGuestSanitizeImageStopsOnFailure(t *testing.T) {
	commands := []string{"systemctl", "apt-get", "cloud-init", "sync", "fstrim"}
	for i, failing := range commands {
		t.Run(failing, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			g.euid = 0
			root := t.TempDir()
			for _, name := range commands {
				stub(t, g, name, `echo `+name+` >>"$HOME/calls"; if [ "$FAIL" = `+name+` ]; then exit 42; fi`)
			}
			put(t, filepath.Join(root, "var/lib/apt/lists/archive"), "fixture", 0600)
			err := g.withEnv("FAIL="+failing).sanitizeImage(t.Context(), root)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 42 || !strings.HasPrefix(err.Error(), failing+": ") {
				t.Fatalf("sanitizeImage error = %v; want %s: exit status 42", err, failing)
			}
			if got, want := read(t, filepath.Join(g.home, "calls")), strings.Join(commands[:i+1], "\n")+"\n"; got != want {
				t.Errorf("commands = %q; want %q", got, want)
			}
		})
	}
}

func TestGuestSanitizeImageRefusesUnexpectedEntries(t *testing.T) {
	for _, tc := range []struct {
		name string
		// dir is created where the image is expected to hold a file, or the reverse for file.
		dir, file string
		wantCalls string
	}{
		{name: "Docker data parent is a file", file: "var/lib", wantCalls: "systemctl\n"},
		{name: "Docker key is a directory", dir: "etc/docker/key.json/nested", wantCalls: "systemctl\n"},
		{name: "host key is a directory", dir: "etc/ssh/ssh_host_ed25519_key/nested", wantCalls: "systemctl\n"},
		{name: "shell history is a directory", dir: "home/dev/.bash_history/nested", wantCalls: "systemctl\n"},
		{name: "ssh directory is a file", file: "etc/ssh", wantCalls: "systemctl\n"},
		{name: "apt lists is a file", file: "var/lib/apt/lists", wantCalls: "systemctl\napt-get\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := sampleGuest(t)
			g.euid = 0
			root := t.TempDir()
			for _, name := range []string{"systemctl", "apt-get", "cloud-init", "sync", "fstrim"} {
				stub(t, g, name, `echo `+name+` >>"$HOME/calls"`)
			}
			if tc.dir != "" {
				if err := os.MkdirAll(filepath.Join(root, tc.dir), 0755); err != nil {
					t.Fatal(err)
				}
			} else {
				put(t, filepath.Join(root, tc.file), "fixture", 0600)
			}
			var pathErr *os.PathError
			if err := g.sanitizeImage(t.Context(), root); !errors.As(err, &pathErr) {
				t.Fatalf("sanitizeImage error = %v; want a path error", err)
			}
			if got := read(t, filepath.Join(g.home, "calls")); got != tc.wantCalls {
				t.Errorf("commands = %q; want %q", got, tc.wantCalls)
			}
		})
	}
}

func TestRemoveImageEntries(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"ssh_host_rsa_key", "ssh_host_rsa_key.pub", ".ssh_host_hidden", "sshd_config", "moduli"} {
		put(t, filepath.Join(dir, name), "fixture", 0600)
	}
	var removed []string
	record := func(path string) error {
		removed = append(removed, filepath.Base(path))
		return nil
	}
	if err := removeImageEntries(dir, "ssh_host_", record); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(removed, " "), "ssh_host_rsa_key ssh_host_rsa_key.pub"; got != want {
		t.Errorf("removed %q; want %q", got, want)
	}

	removed = nil
	if err := removeImageEntries(dir, "", record); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(removed, " "), "moduli ssh_host_rsa_key ssh_host_rsa_key.pub sshd_config"; got != want {
		t.Errorf("removed %q with no prefix; want every visible entry %q", got, want)
	}

	if err := removeImageEntries(filepath.Join(dir, "absent"), "", record); err != nil {
		t.Errorf("missing directory: %v", err)
	}
	failed := errors.New("remove failed")
	if err := removeImageEntries(dir, "", func(string) error { return failed }); !errors.Is(err, failed) {
		t.Errorf("removeImageEntries = %v; want the removal error", err)
	}
}
