package hostinstall

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

const (
	runtimeDir     = "/usr/local/lib/devvm"
	launcher       = "/usr/local/bin/devvm"
	launcherTarget = "../lib/devvm/devvm"
	legacyLauncher = "#!/bin/sh\nexec /usr/local/lib/devvm/devvm.sh \"$@\"\n"
	proxyUnit      = "/etc/systemd/system/devvm-proxy.service"
	squidConf      = "/etc/squid/conf.d/devvm.conf"
)

var binaries = []string{"devvm-host-network", "devvm-guest", "devvm"}

var networkShims = []string{"host-egress.sh", "host-firewall.sh"}

type asset struct {
	source, dest, mode string
}

var egressAssets = []asset{
	{"allowlist.py", "allowlist.py", "0644"},
	{"allowlist.conf", "allowlist.conf", "0644"},
	{"proxy/haproxy.cfg", "haproxy.cfg", "0644"},
	{"proxy/bogons.lst", "bogons.lst", "0644"},
}

var runtimeAssets = []asset{
	{"host/check-packages.py", "host/check-packages.py", "0644"},
	{"devvm.sh", "devvm.sh", "0755"},
	{"guest-setup.sh", "guest-setup.sh", "0755"},
	{"guest-tools.sh", "guest-tools.sh", "0755"},
	{"guest-cloud-tools.sh", "guest-cloud-tools.sh", "0755"},
	{"guest-personal.sh", "guest-personal.sh", "0755"},
	{"gh-auth-setup", "gh-auth-setup", "0755"},
	{"drivers/darwin-lima.sh", "drivers/darwin-lima.sh", "0755"},
	{"drivers/windows-wsl2.sh", "drivers/windows-wsl2.sh", "0755"},
	{"lib/host-vscode-settings.py", "lib/host-vscode-settings.py", "0644"},
	{"lib/clean.py", "lib/clean.py", "0644"},
	{"lib/stats.py", "lib/stats.py", "0644"},
	{"lib/host-proxy-usage.py", "lib/host-proxy-usage.py", "0644"},
}

func (i *installer) installRuntime() error {
	dirs := []string{runtimeDir, runtimeDir + "/drivers", runtimeDir + "/lib", runtimeDir + "/host"}
	for _, dir := range append([]string{"/usr/local", "/usr/local/bin", "/usr/local/lib"}, dirs...) {
		if err := checkDir(i.path(dir), uint32(i.uid)); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(i.path(runtimeDir + "/.egress-rig")); err == nil {
		return fmt.Errorf("the test rig owns %s; tear down the rig before installing devvm", runtimeDir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check egress rig marker: %w", err)
	}
	if err := checkLauncher(i.path(launcher)); err != nil {
		return err
	}
	for _, name := range binaries {
		path := filepath.Join(i.binDir, name)
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("check installer binary %s: %w", path, err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return fmt.Errorf("installer binary is not an executable file: %s", path)
		}
	}
	for _, name := range networkShims {
		if _, err := os.Stat(filepath.Join(i.src, "host", name)); err != nil {
			return fmt.Errorf("check host network shim %s: %w", name, err)
		}
	}
	if err := i.checkHAProxy(); err != nil {
		return err
	}
	for _, dir := range append(dirs, "/usr/local/bin", "/etc/systemd/system/nftables.service.d") {
		if err := i.makeDir(i.path(dir)); err != nil {
			return err
		}
	}
	for _, name := range binaries {
		if err := i.installFile(filepath.Join(i.binDir, name), i.path(filepath.Join(runtimeDir, name)), "0755"); err != nil {
			return err
		}
	}
	for _, name := range networkShims {
		if err := i.installFile(filepath.Join(i.src, "host", name), i.path(filepath.Join(runtimeDir, name)), "0755"); err != nil {
			return err
		}
	}
	for _, assets := range [][]asset{egressAssets, runtimeAssets} {
		for _, f := range assets {
			if err := i.installFile(filepath.Join(i.src, f.source), i.path(filepath.Join(runtimeDir, f.dest)), f.mode); err != nil {
				return err
			}
		}
	}
	if err := i.installServices(); err != nil {
		return err
	}
	if err := publish(i.path(launcher), func(staged string) error {
		return os.Symlink(launcherTarget, staged)
	}); err != nil {
		return err
	}
	for _, name := range []string{
		"devvm-list", "drivers/linux-incus.sh", "drivers/incus-editor.sh",
		"lib/doctor.sh", "lib/guest-doctor.sh", "lib/guest-editor-setup.sh",
	} {
		if err := removeFile(i.path(filepath.Join(runtimeDir, name))); err != nil {
			return err
		}
	}
	return nil
}

func checkDir(path string, uid uint32) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check install directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || stat.Uid != uid || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("refusing unsafe install directory: %s (must be root-owned, not a symlink or group/world writable)", path)
	}
	return nil
}

func checkLauncher(dest string) error {
	info, err := os.Lstat(dest)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check existing devvm launcher: %w", err)
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(dest)
		if err != nil {
			return fmt.Errorf("read devvm link: %w", err)
		}
		if target == launcherTarget {
			return nil
		}
	case info.Mode().IsRegular() && info.Size() == int64(len(legacyLauncher)):
		data, err := os.ReadFile(dest)
		if err != nil {
			return fmt.Errorf("read previous launcher: %w", err)
		}
		if string(data) == legacyLauncher {
			return nil
		}
	}
	return fmt.Errorf("refusing to overwrite unrelated %s; move it aside and retry", dest)
}

var haproxyVersion = regexp.MustCompile(`^HAProxy version ([0-9]+)\.([0-9]+)`)

func (i *installer) checkHAProxy() error {
	if !i.hasCommand("haproxy") {
		return errors.New("haproxy is not installed; install it first: apt install haproxy")
	}
	output, err := i.output("haproxy", "-v")
	if err != nil {
		return err
	}
	first, _, _ := strings.Cut(output, "\n")
	if match := haproxyVersion.FindStringSubmatch(first); match != nil {
		major, majorErr := strconv.Atoi(match[1])
		minor, minorErr := strconv.Atoi(match[2])
		if majorErr == nil && minorErr == nil && (major > 2 || (major == 2 && minor >= 8)) {
			return nil
		}
	}
	return fmt.Errorf("haproxy 2.8 or newer is required (found: %s)", first)
}

func (i *installer) installServices() error {
	if err := i.removeSquidConfig(); err != nil {
		return err
	}
	source := filepath.Join(i.src, "proxy/devvm-proxy.service")
	same, err := sameFileContent(source, i.path(proxyUnit))
	if err != nil {
		return err
	}
	if err := i.installFile(source, i.path(proxyUnit), "0644"); err != nil {
		return err
	}
	if err := i.command("systemctl", "daemon-reload"); err != nil {
		return err
	}
	if !same {
		if err := i.command("systemctl", "try-restart", "devvm-proxy.service"); err != nil {
			fmt.Fprintf(i.stderr, "WARNING: could not restart devvm-proxy.service: %v\n", err)
		}
	}

	if err := i.installFile(filepath.Join(i.src, "proxy/devvm-firewall.service"),
		i.path("/etc/systemd/system/devvm-firewall.service"), "0644"); err != nil {
		return err
	}
	if err := i.installFile(filepath.Join(i.src, "proxy/nftables-devvm.conf"),
		i.path("/etc/systemd/system/nftables.service.d/devvm.conf"), "0644"); err != nil {
		return err
	}
	if err := i.command("systemctl", "daemon-reload"); err != nil {
		return err
	}
	return i.command("systemctl", "enable", "--now", "devvm-firewall.service")
}

func (i *installer) removeSquidConfig() error {
	for _, name := range []string{"squid.conf", "resolve-allowlist.sh"} {
		if err := removeFile(i.path(filepath.Join(runtimeDir, name))); err != nil {
			return err
		}
	}
	if _, err := os.Stat(i.path(squidConf)); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("check old Squid configuration: %w", err)
	}
	for _, name := range []string{squidConf, "/etc/squid/devvm-allowed-domains", "/etc/squid/devvm-proxy.pem"} {
		if err := removeFile(i.path(name)); err != nil {
			return err
		}
	}
	if i.command("systemctl", "is-active", "--quiet", "squid") == nil {
		if err := i.command("systemctl", "restart", "squid"); err != nil {
			fmt.Fprintln(i.stderr, "WARNING: squid did not restart cleanly; stop it (systemctl stop squid) before the next 'devvm up'")
		}
	}
	fmt.Fprintln(i.stdout, "Removed the old Squid drop-in. squid is no longer used by devvm (apt remove squid-openssl if nothing else needs it).")
	return nil
}

func sameFileContent(src, dest string) (bool, error) {
	current, err := os.ReadFile(dest)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read existing install file: %w", err)
	}
	next, err := os.ReadFile(src)
	if err != nil {
		return false, fmt.Errorf("read installer asset: %w", err)
	}
	return bytes.Equal(current, next), nil
}

func removeFile(path string) error {
	// Like rm -f, never remove a directory left by another installer or user.
	if err := syscall.Unlink(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove obsolete file %s: %w", path, err)
	}
	return nil
}
