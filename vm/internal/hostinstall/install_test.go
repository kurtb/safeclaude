package hostinstall

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type fixture struct {
	installer
	out, errs bytes.Buffer
	calls     []string
	t         *testing.T
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	src, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t}
	f.src, f.root, f.binDir = src, t.TempDir(), t.TempDir()
	f.uid, f.stdout, f.stderr = os.Geteuid(), &f.out, &f.errs
	f.hasCommand = func(string) bool { return true }
	f.run = f.commandStub
	return f
}

func (f *fixture) commandStub(out io.Writer, env []string, name string, args ...string) error {
	f.t.Helper()
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	switch name {
	case "install":
		if !slices.Equal(args[1:5], []string{"-o", "root", "-g", "root"}) || args[5] != "-m" || args[7] != "--" {
			f.t.Fatalf("missing install owner, mode or operand separator: %v", args)
		}
		mode, err := strconv.ParseUint(args[6], 8, 32)
		if err != nil {
			return err
		}
		if args[0] == "-d" {
			return os.MkdirAll(args[8], fs.FileMode(mode))
		}
		if args[0] != "-T" {
			f.t.Fatalf("unknown install form: %v", args)
		}
		data, err := os.ReadFile(args[8])
		if err != nil {
			return err
		}
		return os.WriteFile(args[9], data, fs.FileMode(mode))
	case "haproxy":
		_, err := io.WriteString(out, "HAProxy version 2.8.1\nAnother line\n")
		return err
	case "dpkg":
		_, err := io.WriteString(out, "amd64\n")
		return err
	case "systemctl", "/usr/bin/python3":
		return nil
	default:
		f.t.Fatalf("unexpected command: %s %v", name, args)
		return nil
	}
}

func (f *fixture) create(name, data string, mode fs.FileMode) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) hasCall(call string) bool {
	f.t.Helper()
	return slices.Contains(f.calls, call)
}

func TestReadOnlyCheckAndUsage(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		code int
	}{
		{"check as non-root without binaries", []string{"source", "install-host.sh", "--check"}, 0},
		{"install requires root", []string{"source", "install-host.sh"}, 1},
		{"skip-packages requires root", []string{"source", "install-host.sh", "--skip-packages"}, 1},
		{"unknown option", []string{"source", "install-host.sh", "--other"}, 2},
		{"too many arguments", []string{"source", "install-host.sh", "--check", "extra"}, 2},
		{"missing script name", []string{"source"}, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.uid = 1000
			if got := f.runHost(tt.args); got != tt.code {
				t.Fatalf("exit code = %d, want %d: %s", got, tt.code, &f.errs)
			}
			var want []string
			if tt.code == 0 {
				want = []string{"/usr/bin/python3 -IB source/host/check-packages.py"}
			}
			if !reflect.DeepEqual(f.calls, want) {
				t.Fatalf("commands = %v, want %v", f.calls, want)
			}
		})
	}
}

func TestPreflightReportsFailureOnce(t *testing.T) {
	if _, err := os.Stat("/usr/bin/python3"); errors.Is(err, fs.ErrNotExist) {
		t.Skip("system Python is unavailable")
	}
	f := newFixture(t)
	src := t.TempDir()
	f.create(filepath.Join(src, "host/check-packages.py"), "import sys\nprint('FAIL fixture', file=sys.stderr)\nsys.exit(7)\n", 0o644)
	if code := Run("", []string{src, "install-host.sh", "--check"}, &f.out, &f.errs); code != 7 || f.errs.String() != "FAIL fixture\n" {
		t.Fatalf("exit = %d, stderr = %q", code, f.errs.String())
	}
}

func TestInstallFileKeepsPreviousOnFailure(t *testing.T) {
	f := newFixture(t)
	dest := filepath.Join(f.root, "asset")
	f.create(dest, "previous contents", 0o644)
	want := errors.New("copy interrupted")
	f.run = func(out io.Writer, env []string, name string, args ...string) error {
		f.create(args[9], "incomplete contents", 0o644)
		return want
	}
	if err := f.installFile("unused", dest, "0644"); !errors.Is(err, want) {
		t.Fatalf("install error = %v, want %v", err, want)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "previous contents" {
		t.Fatalf("published asset = %q, %v", got, err)
	}
	remaining, err := os.ReadDir(f.root)
	if err != nil || len(remaining) != 1 {
		t.Fatalf("staging files not cleaned: %v, %v", remaining, err)
	}
}

func TestRuntimeInstall(t *testing.T) {
	for _, scenario := range []string{"fresh", "shell upgrade", "unchanged service"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			f.copyBundleWithShims()
			if err := os.MkdirAll(f.path("/etc/systemd/system"), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"devvm", "devvm-host-network", "devvm-guest"} {
				f.create(filepath.Join(f.binDir, name), name+" fixture\n", 0o755)
			}
			const launcherData = "#!/bin/sh\nexec /usr/local/lib/devvm/devvm.sh \"$@\"\n"
			if scenario != "fresh" {
				f.create(f.path(launcher), launcherData, 0o755)
				f.create(f.path(runtimeDir+"/devvm-list"), "old list binary", 0o755)
				for _, name := range []string{"guest-doctor.sh", "guest-editor-setup.sh"} {
					f.create(f.path(runtimeDir+"/lib/"+name), "old guest script", 0o755)
				}
				for _, name := range []string{"devvm-host-network", "host-egress.sh", "host-firewall.sh"} {
					f.create(f.path(runtimeDir+"/"+name), "previous "+name, 0o755)
				}
				f.run = func(out io.Writer, env []string, cmd string, args ...string) error {
					if cmd == "install" && args[0] == "-T" {
						name := filepath.Base(args[9])
						if slices.Contains([]string{"devvm-host-network", "host-egress.sh", "host-firewall.sh"}, name) {
							dest := f.path(runtimeDir + "/" + name)
							if args[9] == dest {
								t.Fatalf("%s was written in place: %v", dest, args)
							}
							if data, err := os.ReadFile(dest); err != nil || string(data) != "previous "+name {
								t.Fatalf("%s not available while staging: %q, %v", dest, data, err)
							}
						}
					}
					return f.commandStub(out, env, cmd, args...)
				}
				if scenario == "shell upgrade" {
					f.create(f.path(squidConf), "old squid config", 0o644)
					f.create(f.path(proxyUnit), "old proxy service", 0o644)
				} else {
					data, err := os.ReadFile(filepath.Join(f.src, "proxy/devvm-proxy.service"))
					if err != nil {
						t.Fatal(err)
					}
					f.create(f.path(proxyUnit), string(data), 0o644)
				}
			}
			if err := f.installRuntime(); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"host-egress.sh", "host-firewall.sh"} {
				want, err := os.ReadFile(filepath.Join(f.src, "host", name))
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(f.path(runtimeDir + "/" + name))
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("installed %s does not match the native shim: %q, %v", name, got, err)
				}
			}
			for _, name := range []string{launcher, runtimeDir + "/devvm", runtimeDir + "/devvm-host-network", runtimeDir + "/devvm-guest", runtimeDir + "/host-firewall.sh"} {
				info, err := os.Stat(f.path(name))
				if err != nil {
					t.Fatal(err)
				}
				if !info.Mode().IsRegular() || info.Mode().Perm() != 0o755 {
					t.Errorf("%s mode = %v, want executable 0755 file", name, info.Mode())
				}
			}
			target, err := filepath.EvalSymlinks(f.path(launcher))
			if err != nil || target != f.path(runtimeDir+"/devvm") {
				t.Fatalf("launcher resolves to %q, err = %v", target, err)
			}
			if err := checkLauncher(f.path(launcher)); err != nil {
				t.Fatalf("reinstall: %v", err)
			}
			for _, name := range []string{
				squidConf, runtimeDir + "/devvm-list",
				runtimeDir + "/lib/guest-doctor.sh", runtimeDir + "/lib/guest-editor-setup.sh",
			} {
				if _, err := os.Lstat(f.path(name)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("legacy file %s still present: %v", name, err)
				}
			}
			if got, want := f.hasCall("systemctl restart squid"), scenario == "shell upgrade"; got != want {
				t.Errorf("Squid restart = %v, want %v", got, want)
			}
			if got, want := f.hasCall("systemctl try-restart devvm-proxy.service"), scenario != "unchanged service"; got != want {
				t.Errorf("proxy restart = %v, want %v", got, want)
			}
			if !f.hasCall("systemctl enable --now devvm-firewall.service") {
				t.Error("firewall unit not enabled")
			}
		})
	}
}

func (f *fixture) copyBundleWithShims() {
	f.t.Helper()
	src := f.t.TempDir()
	if err := os.CopyFS(src, os.DirFS(f.src)); err != nil {
		f.t.Fatal(err)
	}
	f.src = src
	// The host-network port supplies these assets at cutover.
	for name, subcommand := range map[string]string{"host-egress.sh": "apply", "host-firewall.sh": "firewall"} {
		path := filepath.Join(src, "host", name)
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			f.create(path, "#!/bin/sh\nexec /usr/local/lib/devvm/devvm-host-network "+subcommand+" \"$@\"\n", 0o644)
		} else if err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestRuntimeRefusesUnsafeInstall(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(*fixture)
		want  string
	}{
		{"unrelated existing launcher", func(f *fixture) {
			f.create(f.path(launcher), "#!/bin/sh\necho local program\n", 0o755)
		}, "refusing to overwrite unrelated"},
		{"unrelated link to legacy launcher", func(f *fixture) {
			dest := f.path(launcher)
			f.create(dest+".local", legacyLauncher, 0o755)
			if err := os.Symlink(dest+".local", dest); err != nil {
				f.t.Fatal(err)
			}
		}, "refusing to overwrite unrelated"},
		{"writable runtime directory", func(f *fixture) {
			path := f.path(runtimeDir)
			if err := os.MkdirAll(path, 0o755); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Chmod(path, 0o775); err != nil {
				f.t.Fatal(err)
			}
		}, "refusing unsafe install directory"},
		{"rig owns runtime", func(f *fixture) {
			f.create(f.path(runtimeDir+"/.egress-rig"), "", 0o644)
		}, "the test rig owns"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			tt.setup(f)
			err := f.installRuntime()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
			if len(f.calls) > 0 {
				t.Fatalf("commands ran before safety checks: %v", f.calls)
			}
		})
	}
}

func TestReinstallFromRuntimeDirectory(t *testing.T) {
	f := newFixture(t)
	f.copyBundleWithShims()
	f.binDir = f.path(runtimeDir)
	for _, name := range binaries {
		f.create(filepath.Join(f.binDir, name), name, 0o755)
	}
	if err := f.checkBinaries(); err != nil {
		t.Fatal(err)
	}
	if err := f.installRuntime(); err != nil {
		t.Fatal(err)
	}
	for _, name := range binaries {
		data, err := os.ReadFile(filepath.Join(f.binDir, name))
		if err != nil || string(data) != name {
			t.Errorf("reinstalled %s = %q, err = %v", name, data, err)
		}
	}
}

func TestIncompleteRuntimeStopsBeforePackageChanges(t *testing.T) {
	for _, tt := range []struct {
		name string
		perm fs.FileMode
		want string
	}{
		{"missing", 0, "check installer binary"},
		{"not executable", 0o644, "not an executable file"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, mode := range []string{"", "--skip-packages"} {
				f := newFixture(t)
				f.uid = 0
				f.create(filepath.Join(f.binDir, "devvm"), "cli", 0o755)
				if tt.perm != 0 {
					f.create(filepath.Join(f.binDir, "devvm-host-network"), "helper", tt.perm)
					f.create(filepath.Join(f.binDir, "devvm-guest"), "guest", 0o755)
				}
				args := []string{f.src, "./install-host.sh"}
				if mode != "" {
					args = append(args, mode)
				}
				if code := f.runHost(args); code != 1 || !strings.Contains(f.errs.String(), tt.want) || len(f.calls) != 0 {
					t.Errorf("mode %q: exit %d, stderr %q, calls %v", mode, code, &f.errs, f.calls)
				}
			}
		})
	}
}
