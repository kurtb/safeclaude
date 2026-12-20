package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

// DNSConfig renders the dnsmasq options that restrict a bridge to the installed
// allowlist plus this machine's extras. It runs only the root-owned installed
// parser, under sudo when the extras are not readable by the caller.
func (h HostFiles) DNSConfig(ctx context.Context, stderr io.Writer) (string, error) {
	const readAccess = 4 // R_OK
	parser := filepath.Join(h.Dir, "allowlist.py")
	base := filepath.Join(h.Dir, "allowlist.conf")
	extra := filepath.Join(h.Etc, "allowlist.local")
	errUnsafe := errors.New("missing or unsafe installed allowlist files; run sudo ./vm/install-host.sh from a trusted checkout")

	// The parent directory and distribution files are managed by install-host.
	// Mode covers the file type, so a symlink or a setuid parser is refused too.
	info, err := os.Lstat(parser)
	if err != nil || info.Mode() != 0o644 || !ownedBy(info, h.Owner) {
		return "", errUnsafe
	}
	if list, err := os.Stat(base); err != nil || !list.Mode().IsRegular() {
		return "", errUnsafe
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
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout, cmd.Stderr = &raw, stderr
	if err := cmd.Run(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return "", cause
		}
		return "", fmt.Errorf("render allowlist DNS config: %w", err)
	}
	return strings.TrimRight(raw.String(), "\n"), nil
}

func ownedBy(info os.FileInfo, uid uint32) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uid
}

func (d driver) rawDNS(ctx context.Context) (string, error) {
	return d.host.DNSConfig(ctx, d.stderr)
}

func (d driver) checkDNSMasq(ctx context.Context) error {
	return d.command(ctx, nil, d.stdout, d.stderr, python, "-IB", filepath.Join(d.vmDir, "host/check-packages.py"), "--dnsmasq-only")
}

func (d driver) ensureLegacyNetwork(ctx context.Context) error {
	if err := d.checkDNSMasq(ctx); err != nil {
		return err
	}
	raw, err := d.rawDNS(ctx)
	if err != nil {
		return err
	}
	if !d.probe(ctx, "network", "show", legacyNet) {
		if err := d.incus(ctx, "network", "create", legacyNet, "ipv4.address=10.63.0.1/24", "ipv4.nat=false",
			"ipv4.firewall=false", "dns.mode=none", "ipv6.address=none"); err != nil {
			return err
		}
	}
	return d.incus(ctx, "network", "set", legacyNet, "raw.dnsmasq="+raw)
}

func (d driver) createProjectNetwork(ctx context.Context, net, raw string) error {
	return d.incus(ctx, d.projectNetworkArgs(net, raw)...)
}

func (d driver) projectNetworkArgs(net, raw string) []string {
	return []string{"network", "create", net, "ipv4.address=auto", "ipv4.nat=false", "ipv4.firewall=false",
		"ipv6.address=none", "dns.mode=none", "user.devvm.owner=" + d.name, "raw.dnsmasq=" + raw}
}

func (d driver) ensureProjectNetwork(ctx context.Context, net string) error {
	raw, err := d.rawDNS(ctx)
	if err != nil {
		return err
	}
	if !d.probe(ctx, "network", "show", net) {
		if err := d.createProjectNetwork(ctx, net, raw); err != nil && !d.probe(ctx, "network", "show", net) {
			return err
		}
	}
	owner, err := d.output(ctx, "network", "get", net, "user.devvm.owner")
	if err != nil {
		return err
	}
	if owner != d.name {
		return fmt.Errorf("bridge %s is owned by another project", net)
	}
	return d.incus(ctx, "network", "set", net, "raw.dnsmasq="+raw)
}

func (d driver) refresh(ctx context.Context) error {
	if err := d.ensureLegacyNetwork(ctx); err != nil {
		return err
	}
	raw, err := d.rawDNS(ctx)
	if err != nil {
		return err
	}
	out, err := d.output(ctx, "network", "list", "--format", "json")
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
			if err := d.incus(ctx, "network", "set", net.Name, "raw.dnsmasq="+raw); err != nil {
				return err
			}
		}
	}
	return d.applyEgress(ctx)
}

func (d driver) ensureProjectNIC(ctx context.Context, net string) error {
	current, err := d.output(ctx, "config", "device", "get", d.name, "eth0", "network")
	if err != nil {
		return err
	}
	if current == net {
		return nil
	}
	if current != legacyNet {
		return fmt.Errorf("%s has an unexpected eth0 network '%s'; check its NIC before starting it", d.name, current)
	}
	running, err := d.running(ctx)
	if err != nil {
		return err
	}
	if running {
		return fmt.Errorf("stop %s once with devvm stop, then run devvm up to migrate its legacy network", d.name)
	}
	return d.incus(ctx, "config", "device", "set", d.name, "eth0", "network="+net)
}

// checkProjectDevices returns the base image the instance was created from.
func (d driver) checkProjectDevices(ctx context.Context, net string) (string, error) {
	inst, err := d.cli.Instance(ctx, d.stderr, d.name)
	if err != nil {
		return "", err
	}
	return inst.Config["image.devvm.base"], inst.Isolated(net)
}

func (d driver) applyEgress(ctx context.Context) error {
	egress := filepath.Join(d.host.Dir, "devvm-host-network")
	const executeAccess = 1 // X_OK
	if syscall.Access(egress, executeAccess) != nil {
		return errors.New("host egress not installed; from a trusted safeclaude checkout run sudo ./vm/install-host.sh")
	}
	return d.command(ctx, nil, d.stdout, d.stderr, "sudo", egress, "apply")
}

func (d driver) prepare(ctx context.Context, create bool) (string, error) {
	if err := d.ensureLegacyNetwork(ctx); err != nil {
		return "", err
	}
	net, err := projectBridge(d.name)
	if err != nil {
		return "", err
	}
	if err := d.ensureProjectNetwork(ctx, net); err != nil {
		return "", err
	}
	if create {
		if err := d.createIfAbsent(ctx, net); err != nil {
			return "", err
		}
	}
	if err := d.ensureProjectNIC(ctx, net); err != nil {
		return "", err
	}
	base, err := d.checkProjectDevices(ctx, net)
	if err != nil {
		return "", err
	}
	if err := d.applyEgress(ctx); err != nil {
		return "", err
	}
	// Image downloads and the sudo prompt can take minutes after bridge setup.
	return base, d.checkDNSMasq(ctx)
}
