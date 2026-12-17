package hostinstall

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	zabblyURL = "https://pkgs.zabbly.com/incus/stable"
	zabblyKey = "4EFC590696CB15B87C73A3AD82CC8797C838DCFD"
)

func (i *installer) installPackages() error {
	release, err := os.ReadFile(i.path("/etc/os-release"))
	if err != nil {
		return fmt.Errorf("read os-release: %w", err)
	}
	arch, err := i.architecture()
	if err != nil {
		return err
	}
	id, codename := distro(release)
	if !supportedDistro(id, codename, arch) {
		return errors.New("automatic package setup supports Ubuntu 24.04/26.04 and Debian 13 on amd64/arm64; for a manually provisioned host use --skip-packages")
	}

	if err := i.aptUpdate(); err != nil {
		return err
	}
	if err := i.aptInstall("ca-certificates", "curl", "gpg", "gpgv", "python3-apt"); err != nil {
		return err
	}
	indexes, err := i.output("apt-get", "indextargets", "--format", "$(URI)")
	if err != nil {
		return err
	}
	// Reuse the configured source; preflight still verifies candidate provenance.
	if !hasZabblyIndex(indexes) {
		if err := i.configureZabbly(codename, arch); err != nil {
			return err
		}
		if err := i.aptUpdate(); err != nil {
			return err
		}
	}
	if err := i.preflight("--candidates"); err != nil {
		return err
	}
	packages := []string{"incus", "incus-client", "haproxy", "nftables", "dnsmasq-base", "jq", "bind9-dnsutils"}
	if !i.hasCommand("git") {
		packages = append(packages, "git")
	}
	return i.aptInstall(packages...)
}

func distro(release []byte) (id, codename string) {
	for line := range strings.SplitSeq(string(release), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[0] == value[len(value)-1] {
			value = value[1 : len(value)-1]
		}
		switch key {
		case "ID":
			id = value
		case "VERSION_CODENAME":
			codename = value
		}
	}
	return id, codename
}

func supportedDistro(id, codename, arch string) bool {
	if arch != "amd64" && arch != "arm64" {
		return false
	}
	return (id == "ubuntu" && (codename == "noble" || codename == "resolute")) ||
		(id == "debian" && codename == "trixie")
}

func hasZabblyIndex(indexes string) bool {
	for line := range strings.SplitSeq(indexes, "\n") {
		if strings.HasPrefix(line, zabblyURL+"/") {
			return true
		}
	}
	return false
}

func hasPinnedPrimaryKey(result string) bool {
	var fingerprints []string
	primary := false
	for line := range strings.SplitSeq(result, "\n") {
		fields := strings.Split(line, ":")
		switch fields[0] {
		case "pub":
			if primary {
				return false
			}
			primary = true
		case "sub":
			if primary {
				return false
			}
		case "fpr":
			if primary {
				if len(fields) < 10 {
					return false
				}
				fingerprints = append(fingerprints, fields[9])
				primary = false
			}
		}
	}
	return !primary && len(fingerprints) == 1 && fingerprints[0] == zabblyKey
}

func (i *installer) configureZabbly(codename, arch string) (err error) {
	work, err := os.MkdirTemp("", "devvm-apt-")
	if err != nil {
		return fmt.Errorf("create temporary APT directory: %w", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(work); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}()

	const key = "/etc/apt/keyrings/zabbly-incus-stable.asc"
	const source = "/etc/apt/sources.list.d/zabbly-incus-stable.sources"
	repo := fmt.Appendf(nil, "Types: deb\nURIs: %s\nSuites: %s\nComponents: main\nArchitectures: %s\nSigned-By: %s\n",
		zabblyURL, codename, arch, key)
	current, err := os.ReadFile(i.path(source))
	if err == nil && !bytes.Equal(current, repo) {
		return fmt.Errorf("check existing APT source %s before retrying", source)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read existing APT source: %w", err)
	}

	keyFile := filepath.Join(work, "key.asc")
	if err := i.command("curl", "--disable", "--proto", "=https", "--proto-redir", "=https",
		"-fsSL", "https://pkgs.zabbly.com/key.asc", "-o", keyFile); err != nil {
		return err
	}
	result, err := i.output("gpg", "--batch", "--homedir", work, "--with-colons", "--show-keys", keyFile)
	if err != nil {
		return err
	}
	if !hasPinnedPrimaryKey(result) {
		return errors.New("unexpected Zabbly signing key")
	}
	repoFile := filepath.Join(work, "repo")
	if err := os.WriteFile(repoFile, repo, 0o600); err != nil {
		return fmt.Errorf("write Zabbly source: %w", err)
	}
	if err := i.makeDir(filepath.Dir(i.path(key))); err != nil {
		return err
	}
	if err := i.installFile(keyFile, i.path(key), "0644"); err != nil {
		return err
	}
	return i.installFile(repoFile, i.path(source), "0644")
}

func (i *installer) architecture() (string, error) {
	arch, err := i.output("dpkg", "--print-architecture")
	if err != nil {
		return "", fmt.Errorf("cannot determine the release architecture: %w", err)
	}
	return strings.TrimRight(arch, "\n"), nil
}

func (i *installer) aptUpdate() error {
	return i.apt("apt-get", "-o", "APT::Update::Error-Mode=any", "update")
}

func (i *installer) aptInstall(packages ...string) error {
	return i.apt("apt-get", append([]string{"--no-remove", "install", "-y"}, packages...)...)
}

func (i *installer) apt(name string, args ...string) error {
	return i.run(i.stdout, []string{"DEBIAN_FRONTEND=noninteractive"}, name, args...)
}

func (i *installer) preflight(args ...string) error {
	if !i.hasCommand("/usr/bin/python3") {
		return errors.New("FAIL python3: sudo apt install python3-apt")
	}
	return i.command("/usr/bin/python3", append([]string{"-IB", filepath.Join(i.src, "host/check-packages.py")}, args...)...)
}
