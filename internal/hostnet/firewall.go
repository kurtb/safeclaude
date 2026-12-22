package hostnet

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"text/template"
)

var (
	//go:embed firewall.nft.tmpl
	firewallSource string
	firewallPolicy = template.Must(template.New("nftables").Parse(firewallSource))
	interfaceName  = regexp.MustCompile(`^[[:alnum:]_.-]{1,15}$`)
	projectBridge  = regexp.MustCompile(`^dvmp-[a-f0-9]{8}$`)
)

type network struct {
	Interface, Subnet, ProxyIP string
}

func envDefault(key string, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func networkFromEnv() (network, error) {
	n := network{
		Interface: envDefault("DEVVM_NET", "devvmbr0"),
		Subnet:    envDefault("DEVVM_SUBNET", "10.63.0.0/24"),
		ProxyIP:   envDefault("DEVVM_PROXY_IP", "10.63.0.1"),
	}
	if !interfaceName.MatchString(n.Interface) {
		return network{}, errors.New("DEVVM_NET must be a bridge name")
	}
	if prefix, err := netip.ParsePrefix(n.Subnet); err != nil || !prefix.Addr().Is4() {
		return network{}, errors.New("DEVVM_SUBNET must be an IPv4 prefix")
	}
	if addr, err := netip.ParseAddr(n.ProxyIP); err != nil || !addr.Is4() {
		return network{}, errors.New("DEVVM_PROXY_IP must be an IPv4 address")
	}
	return n, nil
}

type address struct {
	Family string
	Local  string
	Bits   int `json:"prefixlen"`
	Scope  string
}

type link struct {
	Name      string    `json:"ifname"`
	Addresses []address `json:"addr_info"`
}

func (h host) addresses() ([]link, error) {
	var out bytes.Buffer
	if err := command(&out, h.stderr, "ip", "-j", "-4", "addr", "show"); err != nil {
		return nil, fmt.Errorf("read interface addresses: %w", err)
	}
	var links []link
	if err := json.Unmarshal(out.Bytes(), &links); err != nil {
		return nil, fmt.Errorf("parse interface addresses: %w", err)
	}
	return links, nil
}

type bridge struct {
	Name    string
	Gateway netip.Prefix
}

func renderFirewall(n network, links []link) ([]byte, error) {
	data := struct {
		network
		Bridges []bridge
	}{network: n}
	for _, link := range links {
		if !projectBridge.MatchString(link.Name) {
			continue
		}
		for _, address := range link.Addresses {
			if address.Family != "inet" || address.Scope != "global" {
				continue
			}
			ip, err := netip.ParseAddr(address.Local)
			if err != nil || !ip.Is4() || address.Bits < 0 || address.Bits > 32 {
				return nil, fmt.Errorf("invalid IPv4 prefix on %s", link.Name)
			}
			data.Bridges = append(data.Bridges, bridge{link.Name, netip.PrefixFrom(ip, address.Bits)})
		}
	}
	var out bytes.Buffer
	if err := firewallPolicy.Execute(&out, data); err != nil {
		return nil, fmt.Errorf("render firewall policy: %w", err)
	}
	return out.Bytes(), nil
}

func (h host) firewall(restore bool) error {
	l, err := lock(filepath.Join(h.runDir, "devvm-firewall.lock"))
	if err != nil {
		return err
	}
	defer l.Close()
	if err := h.trustedDir(h.etcDir); err != nil {
		return err
	}
	state := filepath.Join(h.etcDir, "firewall.nft")
	if restore {
		switch err := h.trusted(state); {
		case err == nil:
			if err := h.loadFirewall(state); err != nil {
				return err
			}
			return h.snapshotFirewall()
		case !errors.Is(err, os.ErrNotExist):
			return err
		}
	}
	n, err := networkFromEnv()
	if err != nil {
		return err
	}
	links, err := h.addresses()
	if err != nil {
		return err
	}
	rules, err := renderFirewall(n, links)
	if err != nil {
		return err
	}
	// Apply both tables in one transaction. Persist only a policy nft accepted.
	return h.installPolicy(state, rules)
}

func (h host) installPolicy(state string, rules []byte) error {
	f, err := os.CreateTemp(h.etcDir, ".firewall.*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	return h.commitPolicy(f, state, rules)
}

func (h host) commitPolicy(f *os.File, state string, rules []byte) error {
	_, err := f.Write(rules)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write candidate firewall policy: %w", err)
	}
	if err := h.loadFirewall(f.Name()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), state); err != nil {
		return fmt.Errorf("persist firewall policy: %w", err)
	}
	return h.snapshotFirewall()
}

func (h host) loadFirewall(path string) error {
	if err := command(h.stdout, h.stderr, "nft", "-f", path); err != nil {
		return fmt.Errorf("load firewall policy: %w", err)
	}
	return nil
}

func (h host) snapshotFirewall() error {
	dir := filepath.Join(h.runDir, "devvm-firewall-applied")
	if err := h.trustedDir(dir); err != nil {
		return err
	}
	for _, family := range []string{"inet", "bridge"} {
		var out bytes.Buffer
		if err := command(&out, h.stderr, "nft", "-s", "list", "table", family, "devvm"); err != nil {
			return fmt.Errorf("read back %s firewall table: %w", family, err)
		}
		if err := writeAtomic(filepath.Join(dir, family), out.Bytes(), 0o644); err != nil {
			return fmt.Errorf("snapshot %s firewall table: %w", family, err)
		}
	}
	return nil
}
