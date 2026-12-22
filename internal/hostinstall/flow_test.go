package hostinstall

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestInstallerCommands(t *testing.T) {
	f := newFixture(t)
	i := newInstaller(f.binDir, &f.out, &f.errs)
	if got := i.path(launcher); got != launcher {
		t.Errorf("launcher = %q, want %q", got, launcher)
	}
	t.Setenv("PATH", f.binDir)
	t.Setenv("DEBIAN_FRONTEND", "interactive")
	if i.hasCommand("apt-get") {
		t.Fatal("found apt-get on empty test PATH")
	}
	f.create(filepath.Join(f.binDir, "apt-get"), `#!/bin/sh
echo "$DEBIAN_FRONTEND: $*"
echo "update diagnostic" >&2
`, 0o755)
	if !i.hasCommand("apt-get") {
		t.Fatal("missing executable on test PATH")
	}
	if err := i.aptUpdate(); err != nil {
		t.Fatal(err)
	}
	if f.out.String() != "noninteractive: -o APT::Update::Error-Mode=any update\n" || f.errs.String() != "update diagnostic\n" {
		t.Fatalf("apt-get stdout = %q, stderr = %q", f.out.String(), f.errs.String())
	}
	if err := i.command("missing"); err == nil || !strings.HasPrefix(err.Error(), "missing:") {
		t.Errorf("missing command error = %v", err)
	}
}

func TestPackageCommandExitStatus(t *testing.T) {
	for _, tt := range []struct {
		script string
		code   int
	}{{"kill -TERM $$", 128 + int(syscall.SIGTERM)}, {"exit 7", 7}} {
		f := runtimeFixture(t)
		f.uid = 0
		f.create(f.path("/etc/os-release"), "ID=ubuntu\nVERSION_CODENAME=noble\n", 0644)
		f.create(filepath.Join(f.binDir, "apt-get"), "#!/bin/sh\n"+tt.script+"\n", 0755)
		t.Setenv("PATH", f.binDir)
		i := newInstaller(f.binDir, &f.out, &f.errs)
		f.run = func(out io.Writer, env []string, name string, args ...string) error {
			if name == "dpkg" {
				return f.commandStub(out, env, name, args...)
			}
			return i.run(out, env, name, args...)
		}
		if code := f.runHost([]string{f.src, "install-host.sh"}); code != tt.code || f.errs.Len() != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, f.errs.String())
		}
	}
}

func runtimeFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.create(filepath.Join(f.binDir, "devvm"), "devvm fixture\n", 0o755)
	return f
}

func TestInstallModes(t *testing.T) {
	for _, tt := range []struct {
		name, mode, pools      string
		storageError, initHint bool
	}{
		{"automatic setup", "", "local\n", false, false},
		{"manual setup needs storage", "--skip-packages", "\n", false, true},
		{"daemon unavailable", "--skip-packages", "", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := runtimeFixture(t)
			f.create(f.path("/etc/os-release"), "ID=ubuntu\nVERSION_CODENAME=noble\n", 0o644)
			var installed, checked bool
			f.check = func(_ context.Context, candidates bool, _, _ io.Writer) error {
				if !candidates {
					if installed != (tt.mode == "") {
						t.Fatal("wrong package state before installed package check")
					}
					checked = true
				}
				return nil
			}
			f.run = func(out io.Writer, env []string, name string, args ...string) error {
				switch name {
				case "apt-get":
					if tt.mode != "" {
						t.Fatal("manual setup ran apt-get")
					}
					if args[0] == "indextargets" {
						_, err := io.WriteString(out, zabblyURL+"/dists/noble/main\n")
						return err
					}
					if args[0] == "--no-remove" && args[3] == "incus" {
						installed = true
					}
					return nil
				case "install":
					if !checked {
						t.Fatal("runtime written before installed package check")
					}
				case "incus":
					if strings.Join(args, " ") != "storage list --format csv -c n" || !f.hasCall("systemctl enable --now devvm-firewall.service") {
						t.Fatalf("unexpected storage probe or order: %v", args)
					}
					if tt.storageError {
						return errors.New("daemon unavailable")
					}
					_, err := io.WriteString(out, tt.pools)
					return err
				}
				return f.commandStub(out, env, name, args...)
			}
			if err := f.install(tt.mode); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(f.out.String(), "Installed "+launcher) || !strings.Contains(f.out.String(), "devvm allow --refresh") ||
				strings.Contains(f.out.String(), "sudo incus admin init --minimal") != tt.initHint ||
				strings.Contains(f.errs.String(), "sudo incus info") != tt.storageError {
				t.Errorf("stdout = %q, stderr = %q", f.out.String(), f.errs.String())
			}
		})
	}
}

func TestInstallStopsBeforePublication(t *testing.T) {
	for _, tt := range []struct{ name, mode, missing, want string }{
		{"missing OS release", "", "", "read os-release"},
		{"missing proxy", "--skip-packages", "haproxy", "haproxy is not installed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := runtimeFixture(t)
			f.hasCommand = func(name string) bool { return name != tt.missing }
			if err := f.install(tt.mode); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("install error = %v, want %q", err, tt.want)
			}
			if _, err := os.Lstat(f.path(runtimeDir)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("runtime changed: %v", err)
			}
		})
	}
}

func TestPublishErrors(t *testing.T) {
	t.Run("missing parent", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "missing", "asset")
		err := publish(dest, func(string) error {
			t.Fatal("staged without a parent directory")
			return nil
		})
		if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "stage "+dest) {
			t.Errorf("staging error = %v", err)
		}
	})
	t.Run("directory in place of file", func(t *testing.T) {
		root := t.TempDir()
		dest := filepath.Join(root, "asset")
		if err := os.Mkdir(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		err := publish(dest, func(staged string) error { return os.WriteFile(staged, []byte("data"), 0o600) })
		if err == nil || !strings.Contains(err.Error(), "replace "+dest) {
			t.Errorf("publish error = %v", err)
		}
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 1 || !entries[0].IsDir() || entries[0].Name() != "asset" {
			t.Errorf("unexpected contents after failed publication: %v, %v", entries, err)
		}
	})
	t.Run("cleanup error preserves original failure", func(t *testing.T) {
		root := t.TempDir()
		parent := filepath.Join(root, "dir")
		if err := os.Mkdir(parent, 0o755); err != nil {
			t.Fatal(err)
		}
		cause := errors.New("copy failed")
		err := publish(filepath.Join(parent, "asset"), func(string) error {
			// Simulate the parent becoming inaccessible before deferred cleanup.
			if err := os.Rename(parent, parent+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("dir", parent); err != nil {
				t.Fatal(err)
			}
			return cause
		})
		if !errors.Is(err, cause) || !errors.Is(err, syscall.ELOOP) {
			t.Errorf("joined publish error = %v", err)
		}
	})
}
