package operator

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/kurtb/safeclaude/vm/internal/guestdoctor"
	"github.com/kurtb/safeclaude/vm/internal/incus"
	"github.com/kurtb/safeclaude/vm/internal/lifecycle"
)

const legacyBridge = "devvmbr0"

// hostState locates what the host installer and the last egress apply left behind.
type hostState struct {
	files    lifecycle.HostFiles
	proxyRun string // files HAProxy loaded on the last successful apply
	nftRun   string // nftables readbacks from the last successful apply
}

var installedHost = hostState{
	files:    lifecycle.Installed,
	proxyRun: "/run/devvm-proxy-applied",
	nftRun:   "/run/devvm-firewall-applied",
}

func (c commands) doctor(ctx context.Context) error {
	failed := false
	check := func(label string, pass bool) {
		if pass {
			fmt.Fprintf(c.stdout, "OK    %s\n", label)
		} else {
			fmt.Fprintf(c.stderr, "FAIL  %s\n", label)
			failed = true
		}
	}

	installed := filepath.Join(c.host.files.Dir, "allowlist.conf")
	checkout := filepath.Join(c.vmDir, "allowlist.conf")
	if override := os.Getenv("DEVVM_CHECKOUT"); override != "" {
		checkout = filepath.Join(override, "vm", "allowlist.conf")
	}
	if sameFile(installed, checkout) && os.Getenv("DEVVM_CHECKOUT") == "" {
		fmt.Fprintln(c.stdout, "SKIP  source allowlist comparison (set DEVVM_CHECKOUT to the safeclaude checkout)")
	} else {
		check("installed base allowlist matches "+checkout, filesEqual(checkout, installed))
	}
	dnsmasq := c.command(ctx, "/usr/bin/python3", "-IB", filepath.Join(c.vmDir, "host", "check-packages.py"), "--dnsmasq-only")
	check("standalone dnsmasq absent, or inactive and (disabled or masked)", dnsmasq.Run() == nil)
	proxy := c.command(ctx, "systemctl", "is-active", "--quiet", "devvm-proxy.service")
	check("dedicated HAProxy service active", proxy.Run() == nil)
	listeners, err := output(c.command(ctx, "ss", "-Hln4t"))
	check("HTTP and HTTPS proxy listeners", err == nil && proxyListening(listeners))
	check("by-name proxy policy matches the installed template", c.host.proxyConfigMatches())
	for _, file := range []string{"haproxy.cfg", "bogons", "allowed-domains"} {
		check(file+" matches the last successful proxy apply", filesEqual(filepath.Join(c.host.files.Etc, file), filepath.Join(c.host.proxyRun, file)))
	}
	c.checkVSCode(ctx)

	net, err := output(c.incus(ctx, "config", "device", "get", c.name, "eth0", "network"))
	if err != nil {
		fmt.Fprintf(c.stderr, "FAIL  could not read the network for %s: %v\n", c.name, err)
		return ErrChecksFailed
	}
	suffix := c.name[strings.LastIndexByte(c.name, '-')+1:]
	if net != legacyBridge && net != "dvmp-"+suffix {
		fmt.Fprintf(c.stderr, "FAIL  %s is attached to an unexpected network: %s\n", c.name, net)
		return ErrChecksFailed
	}
	// One read serves both the device check and the running check below.
	inst, instErr := c.cli.Instance(ctx, c.stderr, c.name)
	check("effective Incus devices limited to root disk and project NIC, no raw.* config", c.checkIsolation(inst, instErr, net))
	check("host nftables enforcement ("+net+")", c.checkFirewall(ctx, net))
	// Render with the driver's own function so doctor checks what up applies.
	expectedDNS, err := c.host.files.DNSConfig(ctx, c.stderr)
	if err != nil {
		fmt.Fprintf(c.stderr, "FAIL  could not render the installed allowlist: %v\n", err)
		return ErrChecksFailed
	}
	actualDNS, err := output(c.incus(ctx, "network", "get", net, "raw.dnsmasq"))
	if err != nil {
		fmt.Fprintf(c.stderr, "FAIL  could not read raw.dnsmasq on %s: %v\n", net, err)
		return ErrChecksFailed
	}
	check("allowlist-only DNS on "+net, actualDNS == expectedDNS)
	domains, ok := domainsFromDNS(expectedDNS)
	if !ok {
		fmt.Fprintln(c.stderr, "FAIL  installed base list and extras must contain exact hostnames")
		return ErrChecksFailed
	}
	applied, err := os.ReadFile(filepath.Join(c.host.proxyRun, "allowed-domains"))
	check("proxy loaded installed base list plus local extras", err == nil && string(applied) == strings.Join(domains, "\n")+"\n")
	c.reportProxyUsage(ctx, net)
	if !inst.Running() {
		fmt.Fprintf(c.stderr, "FAIL  %s must be running for guest checks\n", c.name)
		return ErrChecksFailed
	}
	fmt.Fprintf(c.stdout, "Checking %d allowlisted domains inside %s ...\n", len(domains), c.name)
	err = c.guestStage(ctx, c.stdout, "doctor", domains...)
	if _, ran := err.(*exec.ExitError); err != nil && !ran {
		fmt.Fprintln(c.stderr, err)
	}
	check("guest smoke test", err == nil)
	if failed {
		return ErrChecksFailed
	}
	return nil
}

func sameFile(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

func filesEqual(a, b string) bool {
	first, err := os.ReadFile(a)
	if err != nil {
		return false
	}
	second, err := os.ReadFile(b)
	return err == nil && bytes.Equal(first, second)
}

func proxyListening(listeners string) bool {
	http, https := false, false
	for line := range strings.SplitSeq(listeners, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		http = http || fields[3] == "10.63.0.1:3129"
		https = https || fields[3] == "10.63.0.1:3130"
	}
	return http && https
}

func (h hostState) proxyConfigMatches() bool {
	template, err := os.ReadFile(filepath.Join(h.files.Dir, "haproxy.cfg"))
	if err != nil {
		return false
	}
	applied, err := os.ReadFile(filepath.Join(h.files.Etc, "haproxy.cfg"))
	if err != nil {
		return false
	}
	policy := strings.NewReplacer(
		"@PROXY_IP@", "10.63.0.1",
		"@DOMAINS@", filepath.Join(h.files.Etc, "allowed-domains"),
		"@BOGONS@", filepath.Join(h.files.Etc, "bogons"),
	)
	return string(applied) == policy.Replace(string(template))
}

func (c commands) checkVSCode(ctx context.Context) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".config")
	}
	var dirs []string
	for _, app := range []string{"Code", "Code - Insiders", "devvm-vscode"} {
		dir := filepath.Join(base, app, "User")
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) == 0 {
		fmt.Fprintln(c.stdout, "SKIP  host VS Code Remote-SSH defaults (advisory; no VS Code user data found)")
		return
	}
	cmd := c.command(ctx, "/usr/bin/python3", append([]string{"-IB", filepath.Join(c.vmDir, "lib", "host-vscode-settings.py")}, dirs...)...)
	report, err := combinedOutput(cmd)
	if err == nil {
		fmt.Fprintln(c.stdout, "INFO  host VS Code Remote-SSH defaults (advisory): a host profile sets them; guest settings can override them")
	} else {
		fmt.Fprintln(c.stdout, "WARN  host VS Code Remote-SSH defaults (advisory): no host profile sets them")
	}
	fmt.Fprintln(c.stdout, report)
	fmt.Fprintln(c.stdout, `      Applies only to Remote-SSH. Code in the guest can override these defaults; doctor does not read guest settings.
      Host-side protection: connect from a separate VS Code instance with no signed-in accounts,
      decline sign-in prompts while connected and close forwarded ports you did not start.
      Doctor cannot tell which profile a connection uses or which accounts are signed in.
      See QUICKSTART.md, "VS Code settings for devvm hosts".`)
}

// checkIsolation prints why the instance fails the device and raw-config check.
func (c commands) checkIsolation(inst incus.Instance, readErr error, net string) bool {
	if readErr != nil {
		fmt.Fprintf(c.stderr, "could not read the effective config of %s: %v; inspect: incus config show %s --expanded\n", c.name, readErr, c.name)
		return false
	}
	if err := inst.Isolated(net); err != nil {
		fmt.Fprintln(c.stderr, err)
		return false
	}
	return true
}

func domainsFromDNS(config string) ([]string, bool) {
	var domains []string
	for line := range strings.SplitSeq(config, "\n") {
		if rest, ok := strings.CutPrefix(line, "server=/"); ok {
			name, _, found := strings.Cut(rest, "/")
			if !found || !guestdoctor.IsHostname(name) {
				return nil, false
			}
			domains = append(domains, name)
		}
	}
	return domains, len(domains) > 0
}

func (c commands) reportProxyUsage(ctx context.Context, net string) {
	label := net
	if net == legacyBridge {
		label += " (legacy; quota shared by all VMs on this bridge)"
	}
	if info, err := os.Stat(filepath.Join(c.host.proxyRun, "usage.sock")); err != nil || info.Mode()&os.ModeSocket == 0 {
		fmt.Fprintf(c.stdout, "INFO  proxy connection usage for %s unavailable (no stats socket; after a host upgrade, run devvm allow --refresh)\n", label)
		return
	}
	cidr, err := output(c.incus(ctx, "network", "get", net, "ipv4.address"))
	if err != nil {
		fmt.Fprintf(c.stdout, "INFO  proxy connection usage for %s unavailable (could not read bridge IPv4 subnet)\n", label)
		return
	}
	// Invoke only the root-owned installed helper with sudo, not the checkout.
	cmd := c.command(ctx, "sudo", "-n", "/usr/bin/python3", "-IB", filepath.Join(c.host.files.Dir, "lib", "host-proxy-usage.py"), cidr)
	usage, err := combinedOutput(cmd)
	if err != nil {
		fmt.Fprintf(c.stdout, "INFO  proxy connection usage for %s unavailable (%s)\n", label, usage)
		return
	}
	fmt.Fprintf(c.stdout, "%s for %s\n", usage, label)
}

func (c commands) checkFirewall(ctx context.Context, net string) bool {
	_, networkErr := os.Stat(filepath.Join(c.host.files.Dir, "devvm-host-network"))
	_, firewallErr := os.Stat(filepath.Join(c.host.files.Dir, "host-firewall.sh"))
	readbacks, readbackErr := os.Stat(c.host.nftRun)
	if net == legacyBridge && os.IsNotExist(networkErr) && os.IsNotExist(firewallErr) && (os.IsNotExist(readbackErr) || (readbacks != nil && !readbacks.IsDir())) {
		live, err := output(c.command(ctx, "sudo", "nft", "-s", "list", "table", "inet", "devvm"))
		return err == nil && normalizeLegacyFirewall(live) == legacyFirewall
	}
	for _, family := range []string{"inet", "bridge"} {
		saved, err := os.ReadFile(filepath.Join(c.host.nftRun, family))
		if err == nil && len(saved) > 0 {
			cmd := c.command(ctx, "sudo", "nft", "-s", "list", "table", family, "devvm")
			cmd.Stdout = nil
			live, err := cmd.Output()
			if err == nil && bytes.Equal(live, saved) {
				continue
			}
		}
		fmt.Fprintf(c.stderr, "  %s devvm differs from the applied firewall (or has no readback)\n", family)
		return false
	}
	for _, prop := range []string{"ExecStartPost", "ExecReload", "ExecStopPost"} {
		hooks, err := output(c.command(ctx, "systemctl", "show", "-p", prop, "--value", "nftables.service"))
		if err != nil || !c.host.hasRestoreHook(hooks, networkErr == nil, firewallErr == nil) {
			fmt.Fprintf(c.stderr, "  nftables.service %s does not restore the devvm firewall; rerun sudo ./install-host.sh\n", prop)
			return false
		}
	}
	return true
}

func (h hostState) hasRestoreHook(hooks string, native, legacy bool) bool {
	return native && strings.Contains(hooks, "argv[]="+filepath.Join(h.files.Dir, "devvm-host-network")+" firewall --restore ;") ||
		legacy && strings.Contains(hooks, "argv[]="+filepath.Join(h.files.Dir, "host-firewall.sh")+" --restore ;")
}

func normalizeLegacyFirewall(table string) string {
	var lines []string
	for line := range strings.SplitSeq(table, "\n") {
		if fields := strings.Fields(line); len(fields) != 0 {
			lines = append(lines, strings.Join(fields, " "))
		}
	}
	return strings.Join(lines, "\n")
}

// Original shared-bridge table had no persisted readback; match every rule.
const legacyFirewall = `table inet devvm {
chain prerouting {
type nat hook prerouting priority dstnat; policy accept;
ip saddr 10.63.0.0/24 tcp dport 80 dnat ip to 10.63.0.1:3129
ip saddr 10.63.0.0/24 tcp dport 443 dnat ip to 10.63.0.1:3130
}
chain input {
type filter hook input priority filter; policy accept;
iifname != "devvmbr0" accept
ct state established,related accept
iifname "devvmbr0" udp dport 67 accept
iifname "devvmbr0" ip daddr 10.63.0.1 udp dport 53 accept
iifname "devvmbr0" ip daddr 10.63.0.1 tcp dport { 53, 3129, 3130 } accept
iifname "devvmbr0" drop
}
chain forward {
type filter hook forward priority filter; policy accept;
ct state established,related accept
oifname "devvmbr0" ct state new drop
iifname "devvmbr0" counter reject
}
}`
