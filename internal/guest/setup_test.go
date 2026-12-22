package guest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestWriteMode(t *testing.T) {
	// A restrictive umask must not narrow the requested mode.
	defer syscall.Umask(syscall.Umask(0077))
	for _, tc := range []struct {
		name     string
		existing os.FileMode
		mode     os.FileMode
	}{
		{name: "new file", mode: 0644},
		{name: "new read-only file", mode: 0440},
		{name: "existing private file widened", existing: 0600, mode: 0644},
		{name: "existing open file narrowed", existing: 0666, mode: 0440},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "file")
			if tc.existing != 0 {
				put(t, path, "previous contents, longer than the new ones", tc.existing)
				if err := os.Chmod(path, tc.existing); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeMode(path, []byte("data\n"), tc.mode); err != nil {
				t.Fatal(err)
			}
			if got := read(t, path); got != "data\n" {
				t.Errorf("contents = %q; want %q", got, "data\n")
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != tc.mode {
				t.Errorf("mode = %v, %v; want %v", info.Mode().Perm(), err, tc.mode)
			}
		})
	}

	t.Run("missing directory", func(t *testing.T) {
		err := writeMode(filepath.Join(t.TempDir(), "absent/file"), []byte("data\n"), 0644)
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("writeMode = %v; want a not-exist error", err)
		}
	})
}

func makeDir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
}

const logProvision = `
call="${0##*/} $*"
echo "$call" >> "$HOME/calls"
if [ -n "${FAIL_AT:-}" ]; then
    case "$call" in "$FAIL_AT"*) exit 42 ;; esac
fi
`

// stubProvision logs each request and can fail one command prefix. The test
// PATH contains only local fixtures, even when the test process runs as root.
func stubProvision(t *testing.T, g *guest, names ...string) {
	t.Helper()
	for _, name := range names {
		stub(t, g, name, logProvision+`
case "$call" in
    "id dev") exit 1 ;;
    "dpkg --print-architecture") echo amd64 ;;
    "apt-get "*) test "$DEBIAN_FRONTEND" = noninteractive ;;
    "docker --version") echo docker-version ;;
    "su "*'claude --version') echo claude-version ;;
esac`)
	}
}

func setupFixture(t *testing.T) (*guest, string) {
	t.Helper()
	g, _, _ := sampleGuest(t)
	g.euid = 0
	g = g.withEnv("PATH=" + filepath.Join(g.home, "bin"))
	stubProvision(t, g, "systemctl", "apt-get", "install", "ln", "id", "useradd", "usermod", "su", "dpkg")
	stub(t, g, "curl", `test "${11}" = https://download.docker.com/linux/ubuntu/gpg
echo fixture >"$9"`)
	root := t.TempDir()
	for _, dir := range []string{"etc/sudoers.d", "etc/profile.d", "etc/apt/sources.list.d"} {
		makeDir(t, filepath.Join(root, dir))
	}
	put(t, filepath.Join(root, "etc/os-release"), "VERSION_CODENAME=noble\n", 0644)
	return g, root
}

func TestSetupGuest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
	}{
		{"existing Docker", true},
		{"new Docker", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, root := setupFixture(t)
			if tc.existing {
				stubProvision(t, g, "docker")
			}
			var out strings.Builder
			g.out = &out
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			err := g.setupAt(t.Context(), root, func() (string, error) { return "/staged/guest", nil })
			if err != nil {
				t.Fatal(err)
			}
			for file, want := range map[string]string{
				"etc/systemd/resolved.conf.d/60-devvm-no-cache.conf": "[Resolve]\nCache=no\n",
				"etc/profile.d/devvm-workspace.sh":                   string(workspaceProfile),
				"etc/sudoers.d/dev":                                  "dev ALL=(ALL) NOPASSWD:ALL\n",
			} {
				if got := read(t, filepath.Join(root, file)); got != want {
					t.Errorf("%s = %q, want %q", file, got, want)
				}
			}
			info, err := os.Stat(filepath.Join(root, "etc/sudoers.d/dev"))
			if err != nil || info.Mode().Perm() != 0440 {
				t.Errorf("sudoers mode: %v, %v", info, err)
			}
			calls := read(t, filepath.Join(g.home, "calls"))
			for _, want := range []string{
				"systemctl restart systemd-resolved.service",
				"apt-get install -y ca-certificates curl git jq gh",
				"install -T -m 0755 /staged/guest " + guestBin,
				"ln -sfnT " + guestBin + " /usr/local/bin/gh-auth-setup",
				"useradd -m -s /bin/bash dev", "usermod -aG docker dev",
				"install -d -o dev -g dev -m 0755 /home/dev/workspace",
				"devvm-login " + guestBin + " install-claude",
			} {
				if !strings.Contains(calls, want+"\n") {
					t.Errorf("missing %q in %s", want, calls)
				}
			}
			if tc.existing {
				if strings.Contains(calls, "docker-ce") || !strings.Contains(out.String(), "already installed: docker-version") {
					t.Errorf("existing Docker: calls=%s, output=%s", calls, &out)
				}
			} else {
				want := "deb [arch=amd64 signed-by=" + root + "/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable\n"
				if got := read(t, filepath.Join(root, "etc/apt/sources.list.d/docker.list")); got != want {
					t.Errorf("Docker source = %q, want %q", got, want)
				}
				if !strings.Contains(calls, "apt-get -o APT::Update::Error-Mode=any update\napt-get install -y docker-ce ") {
					t.Errorf("Docker install missing: %s", calls)
				}
			}
			if !strings.Contains(out.String(), "claude: claude-version") {
				t.Errorf("version report: %s", &out)
			}
			if entries, err := os.ReadDir(tmp); err != nil || len(entries) > 0 {
				t.Errorf("Docker temp files: %v, %v", entries, err)
			}
		})
	}
}

func TestSetupCommandFailures(t *testing.T) {
	for _, command := range []string{
		"systemctl restart", "apt-get install -y ca-certificates", "install -T", "ln -sfnT",
		"dpkg --print-architecture", "install -m", "apt-get -o", "apt-get install -y docker-ce",
		"useradd", "usermod", "install -d", "su - dev",
	} {
		t.Run(command, func(t *testing.T) {
			g, root := setupFixture(t)
			g = g.withEnv("FAIL_AT=" + command)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			err := g.setupAt(t.Context(), root, os.Executable)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 42 {
				t.Fatalf("setup = %v, want status 42", err)
			}
			calls := lines(t, filepath.Join(g.home, "calls"))
			if len(calls) == 0 || !strings.HasPrefix(calls[len(calls)-1], command) {
				t.Errorf("continued after failure: %q", calls)
			}
			if entries, err := os.ReadDir(tmp); err != nil || len(entries) > 0 {
				t.Errorf("temporary files: %v, %v", entries, err)
			}
		})
	}
}

func TestSetupFileErrors(t *testing.T) {
	for _, path := range []string{
		"etc/systemd/resolved.conf.d/60-devvm-no-cache.conf",
		"etc/sudoers.d/dev", "etc/profile.d/devvm-workspace.sh",
		"etc/apt/sources.list.d/docker.list",
	} {
		t.Run(path, func(t *testing.T) {
			g, root := setupFixture(t)
			makeDir(t, filepath.Join(root, path))
			if err := g.setupAt(t.Context(), root, os.Executable); !errors.Is(err, syscall.EISDIR) || !strings.Contains(err.Error(), path) {
				t.Errorf("setup = %v, want write failure at %s", err, path)
			}
		})
	}
	for _, dir := range []string{"etc/systemd/resolved.conf.d", "etc/apt/keyrings"} {
		t.Run(dir, func(t *testing.T) {
			g, root := setupFixture(t)
			put(t, filepath.Join(root, dir), "file", 0600)
			if err := g.setupAt(t.Context(), root, os.Executable); err == nil || !strings.Contains(err.Error(), dir) {
				t.Errorf("setup = %v, want mkdir failure at %s", err, dir)
			}
		})
	}
	g, root := setupFixture(t)
	err := g.setupAt(t.Context(), root, func() (string, error) { return "", os.ErrNotExist })
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "locate guest setup binary") {
		t.Errorf("setup = %v", err)
	}
}

func TestDockerRequirements(t *testing.T) {
	g, root := setupFixture(t)
	if err := g.installDocker(t.Context(), t.TempDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing release file = %v", err)
	}
	invalid := t.TempDir()
	put(t, filepath.Join(invalid, "etc/os-release"), "VERSION_CODENAME=bad suite", 0644)
	if err := g.installDocker(t.Context(), invalid); err == nil || !strings.Contains(err.Error(), "Ubuntu codename") {
		t.Errorf("bad suite = %v", err)
	}
	stub(t, g, "dpkg", "echo 'bad arch'")
	if err := g.installDocker(t.Context(), root); err == nil || !strings.Contains(err.Error(), "invalid architecture") {
		t.Errorf("bad architecture = %v", err)
	}
	stub(t, g, "dpkg", "echo arm64")
	stub(t, g, "curl", "exit 22")
	if err := g.installDocker(t.Context(), root); err == nil || !strings.Contains(err.Error(), "curl: exit status 22") {
		t.Errorf("key download = %v", err)
	}
}

func TestInstallerTemporaryDirectories(t *testing.T) {
	g, root := setupFixture(t)
	dev, _, _ := sampleGuest(t)
	dev = dev.withEnv("PATH=" + filepath.Join(dev.home, "bin"))
	missing := filepath.Join(t.TempDir(), "absent")
	t.Setenv("TMPDIR", missing)
	if err := g.installDocker(t.Context(), root); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), missing) {
		t.Errorf("Docker temp dir = %v", err)
	}
	if err := dev.installClaude(t.Context()); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), missing) {
		t.Errorf("Claude temp dir = %v", err)
	}

	var err error = os.ErrExist
	cleanupDir(filepath.Join(root, "etc/os-release/child"), &err)
	if !errors.Is(err, os.ErrExist) || !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("cleanup should preserve both errors: %v", err)
	}
}
