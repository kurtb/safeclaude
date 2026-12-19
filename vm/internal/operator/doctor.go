package operator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/kurtb/safeclaude/vm/internal/guestdoctor"
)

const (
	installedDir = "/usr/local/lib/devvm"
	configDir    = "/etc/devvm"
	proxyRunDir  = "/run/devvm-proxy-applied"
	nftRunDir    = "/run/devvm-firewall-applied"
	legacyBridge = "devvmbr0"
)

func (c commands) doctor() error {
	failed := false
	check := func(label string, pass bool) {
		if pass {
			fmt.Fprintf(c.stdout, "OK    %s\n", label)
		} else {
			fmt.Fprintf(c.stderr, "FAIL  %s\n", label)
			failed = true
		}
	}

	installed := installedDir + "/allowlist.conf"
	checkout := filepath.Join(c.vmDir, "allowlist.conf")
	if override := os.Getenv("DEVVM_CHECKOUT"); override != "" {
		checkout = filepath.Join(override, "vm", "allowlist.conf")
	}
	if sameFile(installed, checkout) && os.Getenv("DEVVM_CHECKOUT") == "" {
		fmt.Fprintln(c.stdout, "SKIP  source allowlist comparison (set DEVVM_CHECKOUT to the safeclaude checkout)")
	} else {
		check("installed base allowlist matches "+checkout, filesEqual(checkout, installed))
	}
	dnsmasq := c.command("/usr/bin/python3", "-IB", filepath.Join(c.vmDir, "host", "check-packages.py"), "--dnsmasq-only")
	check("standalone dnsmasq absent, or inactive and (disabled or masked)", dnsmasq.Run() == nil)
	proxy := c.command("systemctl", "is-active", "--quiet", "devvm-proxy.service")
	check("dedicated HAProxy service active", proxy.Run() == nil)
	listeners, err := output(c.command("ss", "-Hln4t"))
	check("HTTP and HTTPS proxy listeners", err == nil && proxyListening(listeners))
	check("by-name proxy policy matches the installed template", proxyConfigMatches())
	for _, file := range []string{"haproxy.cfg", "bogons", "allowed-domains"} {
		check(file+" matches the last successful proxy apply", filesEqual(configDir+"/"+file, proxyRunDir+"/"+file))
	}
	c.checkVSCode()

	net, err := output(c.command("incus", "config", "device", "get", c.name, "eth0", "network"))
	if err != nil {
		fmt.Fprintf(c.stderr, "FAIL  could not read the network for %s: %v\n", c.name, err)
		return ErrChecksFailed
	}
	suffix := c.name[strings.LastIndexByte(c.name, '-')+1:]
	if net != legacyBridge && net != "dvmp-"+suffix {
		fmt.Fprintf(c.stderr, "FAIL  %s is attached to an unexpected network: %s\n", c.name, net)
		return ErrChecksFailed
	}
	check("effective Incus devices limited to root disk and project NIC, no raw.* config", c.checkProjectDevices(net))
	check("host nftables enforcement ("+net+")", c.checkFirewall(net))
	expectedDNS, err := c.renderDNS()
	if err != nil {
		return ErrChecksFailed
	}
	actualDNS, err := output(c.command("incus", "network", "get", net, "raw.dnsmasq"))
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
	applied, err := os.ReadFile(proxyRunDir + "/allowed-domains")
	check("proxy loaded installed base list plus local extras", err == nil && string(applied) == strings.Join(domains, "\n")+"\n")
	c.reportProxyUsage(net)
	info := c.command("incus", "info", c.name)
	info.Stderr = nil
	status, err := output(info)
	if err != nil || !strings.Contains(strings.ToLower(status), "status: running") {
		fmt.Fprintf(c.stderr, "FAIL  %s must be running for guest checks\n", c.name)
		return ErrChecksFailed
	}
	fmt.Fprintf(c.stdout, "Checking %d allowlisted domains inside %s ...\n", len(domains), c.name)
	err = c.guestStage(c.stdout, "doctor", domains...)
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

func proxyConfigMatches() bool {
	template, err := os.ReadFile(installedDir + "/haproxy.cfg")
	if err != nil {
		return false
	}
	applied, err := os.ReadFile(configDir + "/haproxy.cfg")
	if err != nil {
		return false
	}
	policy := strings.NewReplacer(
		"@PROXY_IP@", "10.63.0.1",
		"@DOMAINS@", configDir+"/allowed-domains",
		"@BOGONS@", configDir+"/bogons",
	)
	return string(applied) == policy.Replace(string(template))
}

func (c commands) checkVSCode() {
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
	cmd := c.command("/usr/bin/python3", append([]string{"-IB", filepath.Join(c.vmDir, "lib", "host-vscode-settings.py")}, dirs...)...)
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

func (c commands) checkProjectDevices(net string) bool {
	cmd := c.command("incus", "list", c.name, "--format", "json")
	cmd.Stdout = nil
	data, err := cmd.Output()
	if err != nil {
		fmt.Fprintf(c.stderr, "Could not read the effective config of %s. Inspect: incus config show %s --expanded\n", c.name, c.name)
		return false
	}
	if problem := projectDeviceProblem(data, c.name, net); problem != "" {
		fmt.Fprintf(c.stderr, "%s Inspect: incus config show %s --expanded\n", problem, c.name)
		return false
	}
	return true
}

func projectDeviceProblem(data []byte, name, net string) string {
	type device struct {
		Type, Path, Pool, Source, Network string
	}
	var instances []struct {
		Name    string
		Devices map[string]device          `json:"expanded_devices"`
		Config  map[string]json.RawMessage `json:"expanded_config"`
	}
	if err := json.Unmarshal(data, &instances); err != nil {
		return fmt.Sprintf("Could not read the effective config of %s.", name)
	}
	for _, inst := range instances {
		if inst.Name != name {
			continue
		}
		nic := inst.Devices["eth0"]
		count, rootDisk := 0, false
		for _, dev := range inst.Devices {
			if dev.Type != "none" {
				count++
			}
			rootDisk = rootDisk || (dev.Type == "disk" && dev.Path == "/" && dev.Pool != "" && dev.Source == "")
		}
		if nic.Type != "nic" || nic.Network != net || count != 2 || !rootDisk {
			break
		}
		if inst.Config == nil {
			return fmt.Sprintf("Could not read the effective config of %s.", name)
		}
		var raw []string
		for key := range inst.Config {
			if strings.HasPrefix(key, "raw.") {
				raw = append(raw, key)
			}
		}
		if len(raw) != 0 {
			slices.Sort(raw)
			return fmt.Sprintf("%s has raw Incus config devvm cannot check: %s. Remove it from the instance or its profiles.", name, strings.Join(raw, ", "))
		}
		return ""
	}
	return fmt.Sprintf("Expected one managed root disk and only the project NIC on %s.", net)
}

func (c commands) renderDNS() (string, error) {
	const parser = installedDir + "/allowlist.py"
	base := installedDir + "/allowlist.conf"
	info, err := os.Stat(parser)
	baseInfo, baseErr := os.Stat(base)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0o644 ||
		info.Sys().(*syscall.Stat_t).Uid != 0 || baseErr != nil || !baseInfo.Mode().IsRegular() {
		fmt.Fprintln(c.stderr, "Missing or unsafe installed allowlist files. Run sudo ./vm/install-host.sh from a trusted checkout.")
		return "", ErrChecksFailed
	}
	upstream := os.Getenv("DEVVM_DNS_UPSTREAM")
	if upstream == "" {
		upstream = "1.1.1.1"
	}
	name := "/usr/bin/python3"
	args := []string{"-IB", parser, "--dns", upstream, base}
	extra := configDir + "/allowlist.local"
	if _, err := os.Stat(extra); err == nil {
		args = append(args, extra)
		if err := syscall.Access(extra, 4); err != nil { // R_OK
			name, args = "sudo", append([]string{name}, args...)
		}
	}
	text, err := output(c.command(name, args...))
	if err != nil {
		fmt.Fprintf(c.stderr, "FAIL  could not render the installed allowlist: %v\n", err)
	}
	return text, err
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

func (c commands) reportProxyUsage(net string) {
	label := net
	if net == legacyBridge {
		label += " (legacy; quota shared by all VMs on this bridge)"
	}
	if info, err := os.Stat(proxyRunDir + "/usage.sock"); err != nil || info.Mode()&os.ModeSocket == 0 {
		fmt.Fprintf(c.stdout, "INFO  proxy connection usage for %s unavailable (no stats socket; after a host upgrade, run devvm allow --refresh)\n", label)
		return
	}
	cidr, err := output(c.command("incus", "network", "get", net, "ipv4.address"))
	if err != nil {
		fmt.Fprintf(c.stdout, "INFO  proxy connection usage for %s unavailable (could not read bridge IPv4 subnet)\n", label)
		return
	}
	// Invoke only the root-owned installed helper with sudo, not the checkout.
	cmd := c.command("sudo", "-n", "/usr/bin/python3", "-IB", installedDir+"/lib/host-proxy-usage.py", cidr)
	usage, err := combinedOutput(cmd)
	if err != nil {
		fmt.Fprintf(c.stdout, "INFO  proxy connection usage for %s unavailable (%s)\n", label, usage)
		return
	}
	fmt.Fprintf(c.stdout, "%s for %s\n", usage, label)
}

func (c commands) checkFirewall(net string) bool {
	_, networkErr := os.Stat(installedDir + "/devvm-host-network")
	_, firewallErr := os.Stat(installedDir + "/host-firewall.sh")
	readbacks, readbackErr := os.Stat(nftRunDir)
	if net == legacyBridge && os.IsNotExist(networkErr) && os.IsNotExist(firewallErr) && (os.IsNotExist(readbackErr) || (readbacks != nil && !readbacks.IsDir())) {
		live, err := output(c.command("sudo", "nft", "-s", "list", "table", "inet", "devvm"))
		return err == nil && normalizeLegacyFirewall(live) == legacyFirewall
	}
	for _, family := range []string{"inet", "bridge"} {
		saved, err := os.ReadFile(nftRunDir + "/" + family)
		if err == nil && len(saved) > 0 {
			cmd := c.command("sudo", "nft", "-s", "list", "table", family, "devvm")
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
		hooks, err := output(c.command("systemctl", "show", "-p", prop, "--value", "nftables.service"))
		if err != nil || !hasRestoreHook(hooks, networkErr == nil, firewallErr == nil) {
			fmt.Fprintf(c.stderr, "  nftables.service %s does not restore the devvm firewall; rerun sudo ./install-host.sh\n", prop)
			return false
		}
	}
	return true
}

func hasRestoreHook(hooks string, native, legacy bool) bool {
	return native && strings.Contains(hooks, "argv[]="+installedDir+"/devvm-host-network firewall --restore ;") ||
		legacy && strings.Contains(hooks, "argv[]="+installedDir+"/host-firewall.sh --restore ;")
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
