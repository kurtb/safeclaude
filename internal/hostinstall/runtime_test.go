package hostinstall

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestInstallPathChecks(t *testing.T) {
	f := newFixture(t)
	file := f.path("/file")
	f.create(file, "regular file", 0o644)
	for _, tt := range []struct {
		name  string
		check func(string) error
		want  string
	}{
		{"directory", func(path string) error { return checkDir(path, uint32(f.uid)) }, "check install directory"},
		{"rig marker", checkRigMarker, "check egress rig marker"},
		{"launcher", checkLauncher, "check existing devvm launcher"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.check(filepath.Join(file, "child")); !errors.Is(err, syscall.ENOTDIR) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("path error = %v, want %q with ENOTDIR", err, tt.want)
			}
		})
	}
	if err := checkDir(f.root, uint32(f.uid)+1); err == nil || !strings.Contains(err.Error(), "unsafe install directory") {
		t.Errorf("wrong owner accepted: %v", err)
	}
}

func TestLauncherDisappearsAfterInspection(t *testing.T) {
	for _, tt := range []struct{ name, want string }{
		{"symlink", "read devvm link"},
		{"legacy script", "read previous launcher"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			path := filepath.Join(f.root, "devvm")
			if tt.name == "symlink" {
				if err := os.Symlink(launcherTarget, path); err != nil {
					t.Fatal(err)
				}
			} else {
				f.create(path, legacyLauncher, 0o755)
			}
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := checkExistingLauncher(path, info); !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("launcher error = %v, want %q with missing file", err, tt.want)
			}
		})
	}
}

func TestProxyVersionBeforeInstall(t *testing.T) {
	for _, tt := range []struct{ name, output, want string }{
		{"command failure", "", "version unavailable"},
		{"too old", "HAProxy version 2.7.10\nextra text\n", "found: HAProxy version 2.7.10)"},
		{"invalid version", "unknown\nHAProxy version 3.0.1", "found: unknown)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.run = func(out io.Writer, env []string, name string, args ...string) error {
				if name != "haproxy" || len(args) != 1 || args[0] != "-v" {
					t.Fatalf("unexpected command %s %v", name, args)
				}
				if tt.output == "" {
					return errors.New(tt.want)
				}
				_, err := io.WriteString(out, tt.output)
				return err
			}
			if err := f.installRuntime(); err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "extra text") {
				t.Errorf("HAProxy error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestFailedRuntimeStepKeepsLauncher(t *testing.T) {
	for _, step := range []string{
		"install -d", "install sizing.lock", "install devvm", "install host-firewall.sh", "install allowlist.conf",
		"install devvm-proxy.service", "systemctl daemon-reload", "install devvm-firewall.service",
		"install devvm.conf", "systemctl daemon-reload after firewall", "systemctl enable --now devvm-firewall.service",
	} {
		t.Run(step, func(t *testing.T) {
			f := runtimeFixture(t)
			f.create(f.path(launcher), legacyLauncher, 0o755)
			failure := errors.New("failed " + step)
			f.run = func(out io.Writer, env []string, name string, args ...string) error {
				call := name + " " + strings.Join(args, " ")
				switch {
				case name == "install" && args[8] == f.path(runtimeDir+"/sizing.lock"):
					call = "install sizing.lock"
				case name == "install" && args[0] == "-d":
					call = "install -d"
				case name == "install":
					call = "install " + filepath.Base(args[9])
				case call == "systemctl daemon-reload" && f.hasCall(call):
					call += " after firewall"
				}
				if call == step {
					return failure
				}
				return f.commandStub(out, env, name, args...)
			}
			if err := f.installRuntime(); !errors.Is(err, failure) {
				t.Fatalf("installation error = %v, want %v", err, failure)
			}
			data, err := os.ReadFile(f.path(launcher))
			if err != nil || string(data) != legacyLauncher {
				t.Errorf("previous launcher lost: %q, %v", data, err)
			}
			if f.hasCall("systemctl enable --now devvm-firewall.service") {
				t.Error("enabled firewall despite failed installation")
			}
		})
	}
}

func TestRuntimePublicationFailures(t *testing.T) {
	t.Run("launcher path occupied during installation", func(t *testing.T) {
		f := runtimeFixture(t)
		f.run = func(out io.Writer, env []string, name string, args ...string) error {
			if name == "systemctl" && args[0] == "enable" {
				f.create(f.path(launcher+"/local"), "keep", 0o644)
			}
			return f.commandStub(out, env, name, args...)
		}
		if err := f.installRuntime(); err == nil || !strings.Contains(err.Error(), "replace "+f.path(launcher)) {
			t.Errorf("launcher publication error = %v", err)
		}
		if got, err := os.ReadFile(f.path(launcher + "/local")); err != nil || string(got) != "keep" {
			t.Errorf("unrelated file changed: %q, %v", got, err)
		}
	})
	t.Run("obsolete file is a directory", func(t *testing.T) {
		f := runtimeFixture(t)
		path := f.path(runtimeDir + "/lib/doctor.sh")
		f.create(filepath.Join(path, "local"), "keep", 0o644)
		if err := f.installRuntime(); err == nil || !strings.Contains(err.Error(), "remove obsolete file "+path) {
			t.Errorf("cleanup error = %v", err)
		}
		if got, err := os.Readlink(f.path(launcher)); err != nil || got != launcherTarget {
			t.Errorf("published launcher = %q, %v", got, err)
		}
	})
}

func TestServiceFiles(t *testing.T) {
	for _, tt := range []struct {
		name, path, want string
	}{
		{"legacy runtime directory", runtimeDir + "/squid.conf/child", "remove obsolete file"},
		{"unreadable Squid path", "/etc/squid/conf.d", "check old Squid configuration"},
		{"Squid config is a directory", squidConf + "/child", "remove obsolete file"},
		{"proxy unit is a directory", proxyUnit + "/child", "read existing install file"},
		{"missing replacement unit", proxyUnit, "read installer asset"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.src = t.TempDir()
			path := f.path(tt.path)
			f.create(path, "existing", 0o644)
			if err := f.installServices(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("service error = %v, want %q", err, tt.want)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "existing" || len(f.calls) != 0 {
				t.Errorf("existing file = %q, %v, commands %v", got, err, f.calls)
			}
		})
	}
}

func TestRestartFailuresWarnAndContinue(t *testing.T) {
	f := runtimeFixture(t)
	f.create(f.path(squidConf), "old config", 0o644)
	f.run = func(out io.Writer, env []string, name string, args ...string) error {
		if name == "systemctl" && (args[0] == "restart" || args[0] == "try-restart") {
			return errors.New("restart failed")
		}
		return f.commandStub(out, env, name, args...)
	}
	if err := f.installRuntime(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"WARNING: squid did not restart cleanly", "WARNING: could not restart devvm-proxy.service: restart failed"} {
		if !strings.Contains(f.errs.String(), want) {
			t.Errorf("missing %q in %q", want, f.errs.String())
		}
	}
	if !f.hasCall("systemctl enable --now devvm-firewall.service") {
		t.Error("restart warnings prevented firewall enablement")
	}
}
