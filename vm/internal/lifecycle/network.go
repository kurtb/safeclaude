package lifecycle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

func projectBridge(name string) (string, error) {
	hash := name[strings.LastIndexByte(name, '-')+1:]
	if !projectHash.MatchString(hash) {
		return "", fmt.Errorf("invalid project name: %s", name)
	}
	return "dvmp-" + hash, nil
}

func (d driver) rawDNS() (string, error) {
	const parser = installed + "/allowlist.py"
	const base = installed + "/allowlist.conf"
	const extra = "/etc/devvm/allowlist.local"
	const readAccess = 4 // R_OK

	// The parent directory and distribution files are managed by install-host.
	p, err := os.Lstat(parser)
	if err != nil || p.Mode() != 0o644 || p.Sys().(*syscall.Stat_t).Uid != 0 {
		return "", errors.New("Missing or unsafe installed allowlist files. Run sudo ./vm/install-host.sh from a trusted checkout")
	}
	if list, err := os.Stat(base); err != nil || !list.Mode().IsRegular() {
		return "", errors.New("Missing or unsafe installed allowlist files. Run sudo ./vm/install-host.sh from a trusted checkout")
	}

	path := python
	args := []string{"-IB", parser, "--dns", envOr("DEVVM_DNS_UPSTREAM", "1.1.1.1"), base}
	if _, err := os.Stat(extra); err == nil {
		args = append(args, extra)
		// Never run code from a checkout with sudo, even when extras are root-only.
		if syscall.Access(extra, readAccess) != nil {
			path, args = "sudo", append([]string{python}, args...)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("check installed allowlist extras: %w", err)
	}

	var raw bytes.Buffer
	err = d.command(nil, &raw, d.stderr, path, args...)
	return strings.TrimRight(raw.String(), "\n"), err
}

func (d driver) checkDNSMasq() error {
	return d.command(nil, d.stdout, d.stderr, python, "-IB", filepath.Join(d.vmDir, "host/check-packages.py"), "--dnsmasq-only")
}

func (d driver) ensureLegacyNetwork() error {
	if err := d.checkDNSMasq(); err != nil {
		return err
	}
	raw, err := d.rawDNS()
	if err != nil {
		return err
	}
	if !d.probe("network", "show", legacyNet) {
		if err := d.incus("network", "create", legacyNet, "ipv4.address=10.63.0.1/24", "ipv4.nat=false",
			"ipv4.firewall=false", "dns.mode=none", "ipv6.address=none"); err != nil {
			return err
		}
	}
	return d.incus("network", "set", legacyNet, "raw.dnsmasq="+raw)
}

func (d driver) createProjectNetwork(net, raw string) error {
	return d.incus(d.projectNetworkArgs(net, raw)...)
}

func (d driver) projectNetworkArgs(net, raw string) []string {
	return []string{"network", "create", net, "ipv4.address=auto", "ipv4.nat=false", "ipv4.firewall=false",
		"ipv6.address=none", "dns.mode=none", "user.devvm.owner=" + d.name, "raw.dnsmasq=" + raw}
}

func (d driver) ensureProjectNetwork(net string) error {
	raw, err := d.rawDNS()
	if err != nil {
		return err
	}
	if !d.probe("network", "show", net) {
		if err := d.createProjectNetwork(net, raw); err != nil && !d.probe("network", "show", net) {
			return err
		}
	}
	owner, err := d.output("network", "get", net, "user.devvm.owner")
	if err != nil {
		return err
	}
	if owner != d.name {
		return fmt.Errorf("bridge %s is owned by another project", net)
	}
	return d.incus("network", "set", net, "raw.dnsmasq="+raw)
}

func (d driver) refresh() error {
	if err := d.ensureLegacyNetwork(); err != nil {
		return err
	}
	raw, err := d.rawDNS()
	if err != nil {
		return err
	}
	out, err := d.output("network", "list", "--format", "json")
	if err != nil {
		return err
	}
	var networks []struct {
		Name   string
		Config map[string]*string
	}
	if err := json.Unmarshal([]byte(out), &networks); err != nil {
		return fmt.Errorf("read Incus networks: %w", err)
	}
	for _, net := range networks {
		hash, ok := strings.CutPrefix(net.Name, "dvmp-")
		if ok && projectHash.MatchString(hash) && net.Config["user.devvm.owner"] != nil {
			if err := d.incus("network", "set", net.Name, "raw.dnsmasq="+raw); err != nil {
				return err
			}
		}
	}
	return d.applyEgress()
}

func (d driver) ensureProjectNIC(net string) error {
	current, err := d.output("config", "device", "get", d.name, "eth0", "network")
	if err != nil {
		return err
	}
	if current == net {
		return nil
	}
	if current != legacyNet {
		return fmt.Errorf("%s has an unexpected eth0 network '%s'; check its NIC before starting it", d.name, current)
	}
	running, err := d.running()
	if err != nil {
		return err
	}
	if running {
		return fmt.Errorf("Stop %s once with devvm stop, then run devvm up to migrate its legacy network", d.name)
	}
	return d.incus("config", "device", "set", d.name, "eth0", "network="+net)
}

type device struct {
	Type, Network, Path, Pool, Source string
}

type instance struct {
	Name           string
	Config         map[string]string
	ExpandedConfig json.RawMessage   `json:"expanded_config"`
	Devices        map[string]device `json:"expanded_devices"`
}

func (d driver) checkProjectDevices(net string) (string, error) {
	out, err := d.output("list", d.name, "--format", "json")
	if err != nil {
		return "", err
	}
	var instances []instance
	if err := json.Unmarshal([]byte(out), &instances); err != nil {
		return "", fmt.Errorf("read Incus instances: %w", err)
	}
	for _, vm := range instances {
		if vm.Name == d.name {
			return vm.checkDevices(net)
		}
	}
	return "", fmt.Errorf("could not find Incus instance %s", d.name)
}

func (vm instance) checkDevices(net string) (string, error) {
	var count int
	var rootDisk bool
	for _, device := range vm.Devices {
		if device.Type != "none" {
			count++
		}
		if device.Type == "disk" && device.Path == "/" && device.Pool != "" && device.Source == "" {
			rootDisk = true
		}
	}
	nic := vm.Devices["eth0"]
	if nic.Type != "nic" || nic.Network != net || count != 2 || !rootDisk {
		return "", fmt.Errorf("Expected one managed root disk and only the project NIC on %s. Inspect: incus config show %s --expanded", net, vm.Name)
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(vm.ExpandedConfig, &config); err != nil || config == nil {
		return "", fmt.Errorf("Could not read the effective config of %s. Inspect: incus config show %s --expanded", vm.Name, vm.Name)
	}
	var raw []string
	for key := range config {
		if strings.HasPrefix(key, "raw.") {
			raw = append(raw, key)
		}
	}
	if len(raw) > 0 {
		slices.Sort(raw)
		return "", fmt.Errorf("%s has raw Incus config devvm cannot check: %s. Remove it from the instance or its profiles. Inspect: incus config show %s --expanded", vm.Name, strings.Join(raw, ", "), vm.Name)
	}
	return vm.Config["image.devvm.base"], nil
}

func (d driver) applyEgress() error {
	const egress = installed + "/devvm-host-network"
	const executeAccess = 1 // X_OK
	if syscall.Access(egress, executeAccess) != nil {
		return errors.New("host egress not installed; from a trusted safeclaude checkout run sudo ./vm/install-host.sh")
	}
	return d.command(nil, d.stdout, d.stderr, "sudo", egress, "apply")
}

func (d driver) prepare(create bool) (string, error) {
	if err := d.ensureLegacyNetwork(); err != nil {
		return "", err
	}
	net, err := projectBridge(d.name)
	if err != nil {
		return "", err
	}
	if err := d.ensureProjectNetwork(net); err != nil {
		return "", err
	}
	if create {
		if err := d.createIfAbsent(net); err != nil {
			return "", err
		}
	}
	if err := d.ensureProjectNIC(net); err != nil {
		return "", err
	}
	base, err := d.checkProjectDevices(net)
	if err != nil {
		return "", err
	}
	if err := d.applyEgress(); err != nil {
		return "", err
	}
	// Image downloads and the sudo prompt can take minutes after bridge setup.
	return base, d.checkDNSMasq()
}
