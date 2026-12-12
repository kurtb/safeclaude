package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const proxyService = "devvm-proxy.service"

type proxyFiles struct {
	config, domains, bogons []byte
}

func (h host) apply() error {
	for _, path := range []string{h.installDir, filepath.Join(h.installDir, "allowlist.py"),
		filepath.Join(h.installDir, "allowlist.conf"), filepath.Join(h.installDir, "haproxy.cfg"),
		filepath.Join(h.installDir, "bogons.lst")} {
		if err := trusted(path); err != nil {
			return fmt.Errorf("%w; run install-host.sh", err)
		}
	}
	if _, err := exec.LookPath("haproxy"); err != nil {
		return errors.New("haproxy is not installed (apt install haproxy)")
	}
	if _, err := os.Stat(h.proxyUnit); err != nil {
		return fmt.Errorf("check devvm-proxy.service: %w; run install-host.sh", err)
	}
	l, err := lock(filepath.Join(h.runDir, "devvm-egress.lock"))
	if err != nil {
		return err
	}
	defer l.Close()
	if err := trustedDir(h.etcDir); err != nil {
		return err
	}
	n, err := networkFromEnv()
	if err != nil {
		return err
	}
	files, err := h.prepareProxyFiles(n)
	if err != nil {
		return err
	}
	if err := h.validateProxy(files); err != nil {
		return err
	}

	applied := filepath.Join(h.runDir, "devvm-proxy-applied")
	action := proxyAction(readProxyFiles(applied), files)
	if err := files.publish(h.etcDir); err != nil {
		return err
	}
	// With the firewall in place first, a stopped proxy cannot expose direct egress.
	if err := h.firewall(false); err != nil {
		return err
	}
	if err := h.updateProxy(action, applied, files); err != nil {
		return err
	}
	fmt.Fprintf(h.stdout, "devvm host egress on %s (%s): by-name proxy (%d hosts) + allowlist DNS + default-deny\n",
		n.Interface, n.Subnet, bytes.Count(files.domains, []byte("\n")))
	return nil
}

func (h host) prepareProxyFiles(n network) (proxyFiles, error) {
	lists := []string{filepath.Join(h.installDir, "allowlist.conf")}
	local := filepath.Join(h.etcDir, "allowlist.local")
	switch err := trusted(local); {
	case err == nil:
		lists = append(lists, local)
	case !errors.Is(err, os.ErrNotExist):
		return proxyFiles{}, err
	}
	var domains bytes.Buffer
	args := append([]string{"-IB", filepath.Join(h.installDir, "allowlist.py")}, lists...)
	if err := command(&domains, h.stderr, "/usr/bin/python3", args...); err != nil {
		return proxyFiles{}, fmt.Errorf("read effective allowlist: %w", err)
	}
	proxy, err := os.ReadFile(filepath.Join(h.installDir, "haproxy.cfg"))
	if err != nil {
		return proxyFiles{}, err
	}
	cfg := strings.NewReplacer(
		"@PROXY_IP@", n.ProxyIP,
		"@DOMAINS@", filepath.Join(h.etcDir, "allowed-domains"),
		"@BOGONS@", filepath.Join(h.etcDir, "bogons"),
	).Replace(string(proxy))
	if dns := os.Getenv("DEVVM_PROXY_DNS"); dns != "" {
		if _, err := os.Stat(filepath.Join(h.installDir, ".egress-rig")); err != nil {
			return proxyFiles{}, errors.New("DEVVM_PROXY_DNS is for the test rig only; refusing")
		}
		dnsAddr, err := netip.ParseAddrPort(dns)
		if err != nil || !dnsAddr.Addr().Is4() {
			return proxyFiles{}, errors.New("DEVVM_PROXY_DNS must be ip:port")
		}
		const resolver = "\n  parse-resolv-conf\n"
		if strings.Count(cfg, resolver) != 1 {
			return proxyFiles{}, errors.New("test rig requires one parse-resolv-conf directive")
		}
		cfg = strings.Replace(cfg, resolver, "\n  nameserver pinned "+dnsAddr.String()+"\n", 1)
	}
	base, err := os.ReadFile(filepath.Join(h.installDir, "bogons.lst"))
	if err != nil {
		return proxyFiles{}, err
	}
	links, err := h.addresses()
	if err != nil {
		return proxyFiles{}, err
	}
	bogons, err := renderBogons(base, links)
	if err != nil {
		return proxyFiles{}, err
	}
	return proxyFiles{config: []byte(cfg), domains: domains.Bytes(), bogons: bogons}, nil
}

func renderBogons(base []byte, links []link) ([]byte, error) {
	var local []string
	for _, link := range links {
		for _, address := range link.Addresses {
			if address.Family != "inet" {
				continue
			}
			addr, err := netip.ParseAddr(address.Local)
			if err != nil || !addr.Is4() {
				return nil, fmt.Errorf("invalid local IPv4 address on %s", link.Name)
			}
			local = append(local, addr.String()+"/32")
		}
	}
	slices.Sort(local)
	var out bytes.Buffer
	out.Write(base)
	out.WriteString("# this host's own addresses, at apply time\n")
	for _, addr := range slices.Compact(local) {
		fmt.Fprintln(&out, addr)
	}
	return out.Bytes(), nil
}

func (h host) validateProxy(files proxyFiles) error {
	dir, err := os.MkdirTemp(h.runDir, "devvm-proxy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cfg := strings.NewReplacer(
		filepath.Join(h.etcDir, "allowed-domains"), filepath.Join(dir, "allowed-domains"),
		filepath.Join(h.etcDir, "bogons"), filepath.Join(dir, "bogons"),
	).Replace(string(files.config))
	files.config = []byte(cfg)
	if err := files.publish(dir); err != nil {
		return err
	}
	if err := command(h.stdout, h.stderr, "haproxy", "-c", "-q", "-f", filepath.Join(dir, "haproxy.cfg")); err != nil {
		return errors.New("generated proxy config is invalid; keeping the existing one")
	}
	return nil
}

func proxyAction(previous, candidate proxyFiles) string {
	if !bytes.Equal(previous.config, candidate.config) || len(previous.domains) == 0 {
		return "restart"
	}
	if !bytes.Equal(previous.domains, candidate.domains) {
		remaining := make(map[string]bool)
		for domain := range strings.SplitSeq(string(candidate.domains), "\n") {
			remaining[domain] = true
		}
		for domain := range strings.SplitSeq(string(previous.domains), "\n") {
			if !remaining[domain] {
				return "restart"
			}
		}
		return "reload"
	}
	if !bytes.Equal(previous.bogons, candidate.bogons) {
		return "reload"
	}
	return ""
}

func readProxyFiles(dir string) proxyFiles {
	// Missing or unreadable snapshots are treated as unknown applied state.
	config, _ := os.ReadFile(filepath.Join(dir, "haproxy.cfg"))
	domains, _ := os.ReadFile(filepath.Join(dir, "allowed-domains"))
	bogons, _ := os.ReadFile(filepath.Join(dir, "bogons"))
	return proxyFiles{config: config, domains: domains, bogons: bogons}
}

func (files proxyFiles) publish(dir string) error {
	for _, file := range []struct {
		name string
		data []byte
	}{
		{"bogons", files.bogons}, {"allowed-domains", files.domains}, {"haproxy.cfg", files.config},
	} {
		if err := writeAtomic(filepath.Join(dir, file.name), file.data, 0o644); err != nil {
			return fmt.Errorf("publish %s: %w", file.name, err)
		}
	}
	return nil
}

func (h host) updateProxy(action, applied string, files proxyFiles) error {
	if err := command(h.stdout, h.stderr, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd units: %w", err)
	}
	// Enabling was best effort; what matters for this apply is the running proxy.
	_ = command(io.Discard, io.Discard, "systemctl", "enable", proxyService)
	if err := command(h.stdout, h.stderr, "systemctl", "is-active", "--quiet", proxyService); err != nil {
		action = "restart"
	}
	if action == "" {
		return nil
	}
	if err := command(h.stdout, h.stderr, "systemctl", action, proxyService); err != nil {
		return errors.New("devvm-proxy failed to start (journalctl -u devvm-proxy); guest egress requires the proxy")
	}
	if action == "restart" {
		fmt.Fprintln(h.stdout, "note: proxy (re)started; any open connections from guests were cut")
	}
	// Compare future applies with what systemd actually loaded, not /etc/devvm.
	if err := trustedDir(applied); err != nil {
		return err
	}
	return files.publish(applied)
}
