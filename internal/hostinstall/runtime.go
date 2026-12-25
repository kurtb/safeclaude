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

var runtimeNames = []string{"devvm", "devvm-guest", "devvm-host-network", "host-egress.sh", "host-firewall.sh"}

type asset struct {
	source, dest, mode string
}

var egressAssets = []asset{
	{"allowlist.conf", "allowlist.conf", "0644"},
	{"proxy/haproxy.cfg", "haproxy.cfg", "0644"},
	{"proxy/bogons.lst", "bogons.lst", "0644"},
}

var runtimeAssets = []asset{
	{"devvm.sh", "devvm.sh", "0755"},
	{"guest-setup.sh", "guest-setup.sh", "0755"},
	{"guest-tools.sh", "guest-tools.sh", "0755"},
	{"guest-cloud-tools.sh", "guest-cloud-tools.sh", "0755"},
	{"guest-personal.sh", "guest-personal.sh", "0755"},
	{"gh-auth-setup", "gh-auth-setup", "0755"},
}

func (i *installer) installRuntime() error {
	dirs := []string{runtimeDir, runtimeDir + "/lib", runtimeDir + "/host"}
	checkDirs := append([]string{"/usr/local", "/usr/local/bin", "/usr/local/lib"}, dirs...)
	for _, dir := range append(checkDirs, runtimeDir+"/drivers", runtimeDir+"/sizing.lock") {
		if err := checkDir(i.path(dir), uint32(i.uid)); err != nil {
			return err
		}
	}
	if err := checkRigMarker(i.path(runtimeDir + "/.egress-rig")); err != nil {
		return err
	}
	if err := checkLauncher(i.path(launcher)); err != nil {
		return err
	}
	if err := i.checkHAProxy(); err != nil {
		return err
	}
	for _, dir := range append(dirs, "/usr/local/bin", "/etc/systemd/system/nftables.service.d") {
		if err := i.makeDir(i.path(dir)); err != nil {
			return err
		}
	}
	// Keep the lock inode stable across upgrades. Only Incus administrators
	// should be able to hold a lock that could prevent other operators starting VMs.
	if err := i.command("install", "-d", "-o", "root", "-g", "incus-admin", "-m", "0750", "--", i.path(runtimeDir+"/sizing.lock")); err != nil {
		return err
	}
	// Install independent copies atomically so a caller using an older unit
	// can still select its operation by executable path during daemon-reload.
	for _, name := range runtimeNames {
		if err := i.installFile(filepath.Join(i.binDir, "devvm"), i.path(filepath.Join(runtimeDir, name)), "0755"); err != nil {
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
	// Upgrades must remove obsolete helpers left by earlier releases.
	for _, name := range []string{
		"host/check-packages.py", "allowlist.py", "devvm-list", "drivers/linux-incus.sh", "drivers/incus-editor.sh",
		"drivers/darwin-lima.sh", "drivers/windows-wsl2.sh",
		"lib/doctor.sh", "lib/guest-doctor.sh", "lib/guest-editor-setup.sh",
		"lib/host-proxy-usage.py", "lib/clean.py", "lib/stats.py", "lib/host-vscode-settings.py",
	} {
		if err := removeFile(i.path(filepath.Join(runtimeDir, name))); err != nil {
			return err
		}
	}
	return nil
}

func checkRigMarker(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("the test rig owns %s; tear down the rig before installing devvm", runtimeDir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check egress rig marker: %w", err)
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
	return checkExistingLauncher(dest, info)
}

func checkExistingLauncher(dest string, info fs.FileInfo) error {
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
		// Preflight has already verified the package, patch level and binary.
		if majorErr == nil && minorErr == nil && (major > 2 || (major == 2 && (minor >= 8 || minor == 4))) {
			return nil
		}
	}
	return fmt.Errorf("haproxy 2.8 or newer or Ubuntu 22.04's updated 2.4 package is required (found: %s)", first)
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
